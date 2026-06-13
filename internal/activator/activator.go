// Package activator is the data path for scale-to-zero Apps. It sits in front
// of services that have been scaled down to nothing, holds the first request
// while it wakes the pods back up, and then proxies through. Once a service is
// warm, requests still pass through here (one extra hop) — Knative famously
// pulls its activator out of the path once a service is up, via the mesh, but
// that needs a mesh and this doesn't, so I kept it simple and in-path and wrote
// down the trade-off rather than hiding it.
//
// The logic in this file is deliberately free of Kubernetes types: it talks to
// a Scaler and a Router interface, which makes the interesting behaviour
// (wake-on-request, request coalescing, idle scale-down) unit-testable without
// a cluster. The Kubernetes-backed implementations live in k8s.go.
package activator

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Target is everything the activator needs to know to wake and reach one App.
type Target struct {
	Namespace    string
	Name         string
	Backend      *url.URL // where to proxy once the pods are up (the -direct Service)
	WakeReplicas int32
	IdleAfter    time.Duration
}

func (t *Target) key() string { return t.Namespace + "/" + t.Name }

// Scaler is the slice of the Deployment world the activator touches.
type Scaler interface {
	// DesiredReplicas is the Deployment's .spec.replicas — what it's been told
	// to run, used by the idle loop to decide whether there's anything to stop.
	DesiredReplicas(ctx context.Context, namespace, name string) (int32, error)
	// ReadyReplicas is how many pods are actually serving right now.
	ReadyReplicas(ctx context.Context, namespace, name string) (int32, error)
	// ScaleTo sets .spec.replicas.
	ScaleTo(ctx context.Context, namespace, name string, replicas int32) error
}

// Router maps an incoming request to the Target that should serve it.
type Router interface {
	Resolve(host string) (*Target, bool)
	Targets() []*Target
}

// Options are the timing knobs. Zero values get sensible defaults.
type Options struct {
	WaitTimeout  time.Duration // how long to hold a request waiting for a cold start
	PollInterval time.Duration // how often to recheck readiness while holding
	ScanInterval time.Duration // how often the idle loop runs
}

// Activator implements http.Handler (the data path) and hosts the idle loop.
type Activator struct {
	router Router
	scaler Scaler
	opts   Options

	now      func() time.Time // injectable clock for tests
	flight   singleflight.Group
	lastSeen sync.Map // target key -> time.Time of the last request we saw
	newProxy func(*Target) http.Handler
}

func New(router Router, scaler Scaler, opts Options) *Activator {
	if opts.WaitTimeout == 0 {
		opts.WaitTimeout = 30 * time.Second
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = 250 * time.Millisecond
	}
	if opts.ScanInterval == 0 {
		opts.ScanInterval = 15 * time.Second
	}
	a := &Activator{router: router, scaler: scaler, opts: opts, now: time.Now}
	a.newProxy = a.defaultProxy
	return a
}

func (a *Activator) defaultProxy(t *Target) http.Handler {
	p := httputil.NewSingleHostReverseProxy(t.Backend)
	p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		// The Deployment reported a ready pod but the dial still failed — racy
		// startup, or the pod went away. Tell the caller to retry rather than
		// surfacing a bare 502.
		w.Header().Set("Retry-After", "1")
		http.Error(w, "plinth activator: upstream unreachable: "+err.Error(), http.StatusServiceUnavailable)
	}
	return p
}

func (a *Activator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	target, ok := a.router.Resolve(r.Host)
	if !ok {
		// We only front scale-to-zero Apps, and we key off the Host header. A
		// miss is almost always a caller using a bare service name with no
		// namespace — see the note in Resolve.
		http.Error(w, "plinth activator: no scale-to-zero App for host "+r.Host, http.StatusNotFound)
		return
	}

	a.lastSeen.Store(target.key(), a.now())
	// Stamp again on the way out so a long-running request can't be reaped by
	// the idle loop while it's still in flight.
	defer a.lastSeen.Store(target.key(), a.now())

	if err := a.ensureAwake(r.Context(), target); err != nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "plinth activator: backend not ready: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	a.newProxy(target).ServeHTTP(w, r)
}

// ensureAwake returns once the target has a ready pod, scaling it up from zero
// if necessary. Concurrent requests to the same cold target collapse into a
// single scale-up via singleflight: without it, a burst of 50 requests to a
// sleeping service fires 50 identical scale patches and hammers the API server
// at exactly the moment the service is most fragile.
func (a *Activator) ensureAwake(ctx context.Context, t *Target) error {
	if ready, err := a.scaler.ReadyReplicas(ctx, t.Namespace, t.Name); err == nil && ready > 0 {
		return nil // already warm — the common case once it's up
	}
	_, err, _ := a.flight.Do(t.key(), func() (any, error) {
		return nil, a.wake(t)
	})
	return err
}

// wake scales the target up and blocks until a pod reports ready. It runs on a
// background context, not the triggering request's: the scale-up is shared
// across every caller waiting on it, so one client hanging up shouldn't abort
// the wake for everyone else.
func (a *Activator) wake(t *Target) error {
	ctx, cancel := context.WithTimeout(context.Background(), a.opts.WaitTimeout)
	defer cancel()

	if err := a.scaler.ScaleTo(ctx, t.Namespace, t.Name, t.WakeReplicas); err != nil {
		return fmt.Errorf("scale up: %w", err)
	}

	tick := time.NewTicker(a.opts.PollInterval)
	defer tick.Stop()
	for {
		if ready, err := a.scaler.ReadyReplicas(ctx, t.Namespace, t.Name); err == nil && ready > 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out after %s waiting for a ready pod", a.opts.WaitTimeout)
		case <-tick.C:
		}
	}
}

// RunScaler is the idle loop: it periodically scales to zero anything that
// hasn't been touched within its IdleAfter window. Blocks until ctx is done, so
// it's meant to be run as a manager Runnable.
func (a *Activator) RunScaler(ctx context.Context) {
	t := time.NewTicker(a.opts.ScanInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.scaleDownIdle(ctx)
		}
	}
}

func (a *Activator) scaleDownIdle(ctx context.Context) {
	logger := log.FromContext(ctx)
	now := a.now()
	for _, t := range a.router.Targets() {
		if last, ok := a.lastSeen.Load(t.key()); ok {
			if now.Sub(last.(time.Time)) < t.IdleAfter {
				continue // touched recently, leave it warm
			}
		}
		desired, err := a.scaler.DesiredReplicas(ctx, t.Namespace, t.Name)
		if err != nil || desired == 0 {
			continue // can't tell, or already asleep
		}
		if err := a.scaler.ScaleTo(ctx, t.Namespace, t.Name, 0); err != nil {
			logger.Error(err, "scale to zero failed", "app", t.key())
			continue
		}
		logger.Info("scaled to zero", "app", t.key())
	}
}
