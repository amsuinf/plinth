package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	plinthv1alpha1 "github.com/asif/plinth/api/v1alpha1"
)

// These tests run against a real API server (etcd + kube-apiserver) started by
// envtest — no kubelet, so pods never actually go Running. That's fine: what we
// want to prove is that the operator translates an App into the right objects
// and keeps them there, which is API-server-level behaviour. Pod readiness is
// the kubelet's job and not what this code does.

var (
	k8sClient client.Client
	testEnv   *envtest.Environment
	cancel    context.CancelFunc
)

const activatorDNS = "plinth-activator.plinth-system.svc.cluster.local"

func TestMain(m *testing.M) {
	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))

	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	if err != nil {
		// Almost always "no envtest binaries" — skip rather than fail so a
		// plain `go test ./...` on a laptop without the assets stays green.
		// CI sets KUBEBUILDER_ASSETS (see the Makefile / ci.yml), so it runs.
		fmt.Fprintln(os.Stderr, "envtest unavailable, skipping controller tests:", err)
		fmt.Fprintln(os.Stderr, "  set it up with: make envtest")
		os.Exit(0)
	}

	scheme := runtime.NewScheme()
	utilMust(clientgoscheme.AddToScheme(scheme))
	utilMust(plinthv1alpha1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"}, // off
	})
	if err != nil {
		panic(err)
	}
	if err := (&AppReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Recorder:         mgr.GetEventRecorderFor("plinth-test"),
		ActivatorService: activatorDNS,
	}).SetupWithManager(mgr); err != nil {
		panic(err)
	}

	var ctx context.Context
	ctx, cancel = context.WithCancel(context.Background())
	go func() {
		if err := mgr.Start(ctx); err != nil {
			panic(err)
		}
	}()

	// A direct (non-cached) client for assertions, so reads aren't subject to
	// the informer cache lagging behind a write we just made.
	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		panic(err)
	}

	code := m.Run()
	cancel()
	_ = testEnv.Stop()
	os.Exit(code)
}

func TestStaticAppGetsHardenedDeployment(t *testing.T) {
	ctx := context.Background()
	app := newApp("web", func(a *plinthv1alpha1.App) {
		a.Spec.Replicas = 2
	})
	mustCreate(t, ctx, app)
	defer mustDelete(t, ctx, app)

	var dep appsv1.Deployment
	eventually(t, func() error { return getOwned(ctx, app, "web", &dep) })

	if got := *dep.Spec.Replicas; got != 2 {
		t.Errorf("replicas = %d, want 2", got)
	}

	// The whole value proposition is the hardening, so assert it explicitly.
	c := dep.Spec.Template.Spec.Containers[0]
	sc := c.SecurityContext
	switch {
	case sc == nil:
		t.Fatal("container has no securityContext — hardening missing")
	case sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem:
		t.Error("want readOnlyRootFilesystem=true")
	case sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot:
		t.Error("want runAsNonRoot=true")
	case sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation:
		t.Error("want allowPrivilegeEscalation=false")
	case sc.Capabilities == nil || len(sc.Capabilities.Drop) == 0 || sc.Capabilities.Drop[0] != "ALL":
		t.Error("want all capabilities dropped")
	}
	if amt := dep.Spec.Template.Spec.AutomountServiceAccountToken; amt == nil || *amt {
		t.Error("want automountServiceAccountToken=false")
	}
	// Probes default to TCP when no healthPath is set.
	if c.ReadinessProbe == nil || c.ReadinessProbe.TCPSocket == nil {
		t.Error("want a TCP readiness probe by default")
	}

	// Owner reference must point back at the App (this is what enables GC and
	// self-healing).
	if !ownedBy(dep.OwnerReferences, app) {
		t.Error("Deployment is not owned by the App")
	}

	var svc corev1.Service
	eventually(t, func() error { return getOwned(ctx, app, "web", &svc) })
	if svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("service type = %s, want ClusterIP", svc.Spec.Type)
	}

	// Two replicas → there should be a PodDisruptionBudget.
	var pdb policyv1.PodDisruptionBudget
	eventually(t, func() error { return getOwned(ctx, app, "web", &pdb) })

	var np networkingv1.NetworkPolicy
	eventually(t, func() error { return getOwned(ctx, app, "web", &np) })

	// Status should report the mode and observe the right generation.
	eventually(t, func() error {
		var got plinthv1alpha1.App
		if err := k8sClient.Get(ctx, key(app), &got); err != nil {
			return err
		}
		if got.Status.Mode != "Static" {
			return fmt.Errorf("mode = %q, want Static", got.Status.Mode)
		}
		if got.Status.ObservedGeneration != got.Generation {
			return fmt.Errorf("observedGeneration %d != generation %d", got.Status.ObservedGeneration, got.Generation)
		}
		if apimeta.FindStatusCondition(got.Status.Conditions, plinthv1alpha1.ConditionReady) == nil {
			return fmt.Errorf("no Ready condition set yet")
		}
		return nil
	})
}

func TestScaleToZeroWiring(t *testing.T) {
	ctx := context.Background()
	app := newApp("sleepy", func(a *plinthv1alpha1.App) {
		a.Spec.ScaleToZero = &plinthv1alpha1.ScaleToZeroSpec{
			IdleAfter:    metav1.Duration{Duration: time.Minute},
			WakeReplicas: 1,
		}
	})
	mustCreate(t, ctx, app)
	defer mustDelete(t, ctx, app)

	// Born asleep.
	var dep appsv1.Deployment
	eventually(t, func() error { return getOwned(ctx, app, "sleepy", &dep) })
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Errorf("scale-to-zero Deployment should start at 0 replicas, got %v", dep.Spec.Replicas)
	}

	// Front-door Service is an ExternalName aimed at the activator.
	var front corev1.Service
	eventually(t, func() error { return getOwned(ctx, app, "sleepy", &front) })
	if front.Spec.Type != corev1.ServiceTypeExternalName {
		t.Errorf("front Service type = %s, want ExternalName", front.Spec.Type)
	}
	if front.Spec.ExternalName != activatorDNS {
		t.Errorf("front Service externalName = %q, want %q", front.Spec.ExternalName, activatorDNS)
	}

	// And a -direct Service the activator dials.
	var direct corev1.Service
	eventually(t, func() error { return getOwned(ctx, app, "sleepy-direct", &direct) })
	if direct.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("direct Service type = %s, want ClusterIP", direct.Spec.Type)
	}

	// No HPA for a scale-to-zero App, and no PDB (it floors at zero).
	consistently(t, func() error {
		var hpa autoscalingv2.HorizontalPodAutoscaler
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: "sleepy"}, &hpa)
		if err == nil {
			return fmt.Errorf("unexpected HPA for a scale-to-zero App")
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		return nil
	})

	eventually(t, func() error {
		var got plinthv1alpha1.App
		if err := k8sClient.Get(ctx, key(app), &got); err != nil {
			return err
		}
		if got.Status.Mode != "ScaleToZero" {
			return fmt.Errorf("mode = %q, want ScaleToZero", got.Status.Mode)
		}
		cond := apimeta.FindStatusCondition(got.Status.Conditions, plinthv1alpha1.ConditionReady)
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "ScaledToZero" {
			return fmt.Errorf("Ready condition = %+v, want True/ScaledToZero", cond)
		}
		return nil
	})
}

func TestAutoscalingCreatesHPA(t *testing.T) {
	ctx := context.Background()
	app := newApp("api", func(a *plinthv1alpha1.App) {
		a.Spec.Autoscaling = &plinthv1alpha1.AutoscalingSpec{
			MinReplicas: 2, MaxReplicas: 5, TargetCPUUtilization: 70,
		}
	})
	mustCreate(t, ctx, app)
	defer mustDelete(t, ctx, app)

	var hpa autoscalingv2.HorizontalPodAutoscaler
	eventually(t, func() error { return getOwned(ctx, app, "api", &hpa) })
	if *hpa.Spec.MinReplicas != 2 || hpa.Spec.MaxReplicas != 5 {
		t.Errorf("HPA bounds = %d..%d, want 2..5", *hpa.Spec.MinReplicas, hpa.Spec.MaxReplicas)
	}

	// The operator sets the initial replica count to the HPA floor, then must
	// leave .spec.replicas alone forever after so it doesn't fight the HPA.
	var dep appsv1.Deployment
	eventually(t, func() error { return getOwned(ctx, app, "api", &dep) })
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 2 {
		t.Errorf("initial replicas = %v, want 2 (the HPA floor)", dep.Spec.Replicas)
	}
}

// TestSelfHealing is the operator's headline trick: delete a managed object and
// it comes straight back, because the owner reference fires the watch.
func TestSelfHealing(t *testing.T) {
	ctx := context.Background()
	app := newApp("healme", func(a *plinthv1alpha1.App) { a.Spec.Replicas = 1 })
	mustCreate(t, ctx, app)
	defer mustDelete(t, ctx, app)

	var dep appsv1.Deployment
	eventually(t, func() error { return getOwned(ctx, app, "healme", &dep) })
	uidBefore := dep.UID

	if err := k8sClient.Delete(ctx, &dep); err != nil {
		t.Fatalf("delete deployment: %v", err)
	}

	// It should be recreated with a fresh UID.
	eventually(t, func() error {
		var got appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: "healme"}, &got); err != nil {
			return err
		}
		if got.UID == uidBefore {
			return fmt.Errorf("same object, not recreated yet")
		}
		return nil
	})
}

// --- helpers ---------------------------------------------------------------

func utilMust(err error) {
	if err != nil {
		panic(err)
	}
}

func newApp(name string, mut func(*plinthv1alpha1.App)) *plinthv1alpha1.App {
	app := &plinthv1alpha1.App{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       plinthv1alpha1.AppSpec{Image: "ghcr.io/asif/echo:1.0.0", Port: 8080},
	}
	if mut != nil {
		mut(app)
	}
	return app
}

func key(app *plinthv1alpha1.App) types.NamespacedName {
	return types.NamespacedName{Namespace: app.Namespace, Name: app.Name}
}

func mustCreate(t *testing.T, ctx context.Context, app *plinthv1alpha1.App) {
	t.Helper()
	if err := k8sClient.Create(ctx, app); err != nil {
		t.Fatalf("create App: %v", err)
	}
}

func mustDelete(t *testing.T, ctx context.Context, app *plinthv1alpha1.App) {
	t.Helper()
	_ = k8sClient.Delete(ctx, app)
}

// getOwned fetches a namespaced object by name into out.
func getOwned(ctx context.Context, app *plinthv1alpha1.App, name string, out client.Object) error {
	return k8sClient.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: name}, out)
}

func ownedBy(refs []metav1.OwnerReference, app *plinthv1alpha1.App) bool {
	for _, r := range refs {
		if r.Kind == "App" && r.Name == app.Name && r.Controller != nil && *r.Controller {
			return true
		}
	}
	return false
}

func eventually(t *testing.T, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		if last = fn(); last == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("condition not met within timeout: %v", last)
}

// consistently asserts fn stays nil for a short window — used to prove a thing
// that shouldn't exist keeps not existing (rather than just not existing yet).
func consistently(t *testing.T, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := fn(); err != nil {
			t.Fatalf("condition violated: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
