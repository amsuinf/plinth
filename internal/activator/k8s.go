package activator

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	plinthv1alpha1 "github.com/asif/plinth/api/v1alpha1"
)

// --- Scaler backed by the Kubernetes API ----------------------------------

// K8sScaler reads Deployment state and patches replica counts. Reads come off
// the manager's cache (cheap, in-memory); only ScaleTo hits the API server.
type K8sScaler struct {
	Client client.Client
}

func (s *K8sScaler) get(ctx context.Context, ns, name string) (*appsv1.Deployment, error) {
	var dep appsv1.Deployment
	err := s.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &dep)
	return &dep, err
}

func (s *K8sScaler) DesiredReplicas(ctx context.Context, ns, name string) (int32, error) {
	dep, err := s.get(ctx, ns, name)
	if err != nil {
		return 0, err
	}
	if dep.Spec.Replicas == nil {
		return 0, nil
	}
	return *dep.Spec.Replicas, nil
}

func (s *K8sScaler) ReadyReplicas(ctx context.Context, ns, name string) (int32, error) {
	dep, err := s.get(ctx, ns, name)
	if err != nil {
		return 0, err
	}
	return dep.Status.ReadyReplicas, nil
}

func (s *K8sScaler) ScaleTo(ctx context.Context, ns, name string, replicas int32) error {
	dep, err := s.get(ctx, ns, name)
	if err != nil {
		return err
	}
	if dep.Spec.Replicas != nil && *dep.Spec.Replicas == replicas {
		return nil // already where we want it; don't generate a no-op write
	}
	patch := client.MergeFrom(dep.DeepCopy())
	dep.Spec.Replicas = &replicas
	return s.Client.Patch(ctx, dep, patch)
}

// --- Routing table + the controller that keeps it current ------------------

// Table is the in-memory map from (namespace, name) to Target. It's rebuilt
// continuously by RouteReconciler as Apps come and go, and read on the hot path
// by Resolve, so it's behind an RWMutex.
type Table struct {
	mu    sync.RWMutex
	byKey map[string]*Target
}

func NewTable() *Table {
	return &Table{byKey: make(map[string]*Target)}
}

func (t *Table) Upsert(target *Target) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.byKey[target.key()] = target
}

func (t *Table) Delete(ns, name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byKey, ns+"/"+name)
}

func (t *Table) Targets() []*Target {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]*Target, 0, len(t.byKey))
	for _, v := range t.byKey {
		out = append(out, v)
	}
	return out
}

// Resolve turns an HTTP Host header into a Target. The Host must carry at least
// "<name>.<namespace>" — a bare service name with no namespace is unresolvable,
// because the activator fronts every namespace and a CNAME doesn't tell us
// which one the caller meant. In practice internal callers use the
// "<name>.<namespace>" form anyway; the README spells this out as a constraint.
func (t *Table) Resolve(host string) (*Target, bool) {
	ns, name, ok := splitHost(host)
	if !ok {
		return nil, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	target, ok := t.byKey[ns+"/"+name]
	return target, ok
}

func splitHost(host string) (ns, name string, ok bool) {
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i] // drop the port
	}
	parts := strings.Split(host, ".")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	// <name>.<namespace>.svc.cluster.local -> name=parts[0], namespace=parts[1]
	return parts[1], parts[0], true
}

// RouteReconciler watches Apps and keeps the Table in sync. It's a normal
// controller-runtime reconciler — the activator doesn't need its own bespoke
// informer plumbing, it just reconciles a different projection of the same App
// objects the operator does.
type RouteReconciler struct {
	client.Client
	Table *Table
}

func (rr *RouteReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var app plinthv1alpha1.App
	if err := rr.Get(ctx, req.NamespacedName, &app); err != nil {
		if apierrors.IsNotFound(err) {
			rr.Table.Delete(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Only scale-to-zero Apps route through the activator. If an App had STZ
	// turned off, drop its entry.
	if app.Spec.ScaleToZero == nil {
		rr.Table.Delete(app.Namespace, app.Name)
		return ctrl.Result{}, nil
	}

	backend, err := url.Parse(fmt.Sprintf(
		"http://%s-direct.%s.svc.cluster.local:%d", app.Name, app.Namespace, app.Spec.Port))
	if err != nil {
		return ctrl.Result{}, err
	}

	wake := app.Spec.ScaleToZero.WakeReplicas
	if wake < 1 {
		wake = 1
	}
	idle := app.Spec.ScaleToZero.IdleAfter.Duration
	if idle <= 0 {
		idle = 5 * time.Minute
	}

	rr.Table.Upsert(&Target{
		Namespace:    app.Namespace,
		Name:         app.Name,
		Backend:      backend,
		WakeReplicas: wake,
		IdleAfter:    idle,
	})
	return ctrl.Result{}, nil
}

func (rr *RouteReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&plinthv1alpha1.App{}).
		Named("activator-routes").
		Complete(rr)
}
