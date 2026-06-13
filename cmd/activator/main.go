// activator is the scale-to-zero data path. It runs as a single always-on
// Deployment in plinth-system; scale-to-zero Apps point their front-door
// Service at it (via ExternalName), so a request to a sleeping service lands
// here. We wake the pods, hold the request until one is ready, then proxy.
//
// It also runs the idle loop that scales those services back down. The watching
// and scaling are plain controller-runtime; the interesting behaviour is in
// internal/activator.
//
// Deliberately single-replica (see config/activator): the "last request seen"
// clock that drives scale-down lives in memory, and two replicas with two
// different clocks would scale each other's traffic to zero. A multi-replica
// activator needs that signal to come from somewhere shared (a metrics
// pipeline, like Knative's autoscaler) — noted in docs/decisions.md.
package main

import (
	"context"
	"flag"
	"net/http"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	plinthv1alpha1 "github.com/asif/plinth/api/v1alpha1"
	"github.com/asif/plinth/internal/activator"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(plinthv1alpha1.AddToScheme(scheme))
}

func main() {
	var (
		dataAddr    string
		metricsAddr string
		probeAddr   string
		opts        activator.Options
	)
	flag.StringVar(&dataAddr, "data-address", ":8080", "Address the proxy data path listens on.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8443", "Address the metrics endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health probe endpoint binds to.")
	flag.DurationVar(&opts.WaitTimeout, "wait-timeout", 30*time.Second, "How long to hold a request waiting for a cold start.")
	flag.DurationVar(&opts.PollInterval, "poll-interval", 250*time.Millisecond, "How often to recheck pod readiness while holding a request.")
	flag.DurationVar(&opts.ScanInterval, "scan-interval", 15*time.Second, "How often the idle loop checks for services to scale down.")

	zapOpts := zap.Options{Development: false}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	setupLog := ctrl.Log.WithName("setup")

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr, SecureServing: true},
		HealthProbeBindAddress: probeAddr,
		// No leader election: this is a single-replica data-plane component, not
		// a controller we want exactly one of across many replicas.
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	table := activator.NewTable()
	if err := (&activator.RouteReconciler{Client: mgr.GetClient(), Table: table}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to set up route reconciler")
		os.Exit(1)
	}

	act := activator.New(table, &activator.K8sScaler{Client: mgr.GetClient()}, opts)

	// The proxy data path, run as a manager Runnable so it starts after the
	// cache is warm (otherwise the routing table would be empty and every early
	// request would 404) and shuts down with everything else.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		srv := &http.Server{Addr: dataAddr, Handler: act, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		}()
		setupLog.Info("activator data path listening", "addr", dataAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	})); err != nil {
		setupLog.Error(err, "unable to add data path")
		os.Exit(1)
	}

	// The idle scale-down loop.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		act.RunScaler(ctx)
		return nil
	})); err != nil {
		setupLog.Error(err, "unable to add idle loop")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting activator")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running activator")
		os.Exit(1)
	}
}
