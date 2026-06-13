// Package controller holds the App reconciler — the loop that turns one App
// resource into the Deployment, Service(s), HPA, PodDisruptionBudget,
// NetworkPolicy and ServiceMonitor around it, and keeps them that way.
//
// The whole thing is level-triggered: Reconcile doesn't care *what* changed, it
// just drives the world toward the App's spec from wherever it currently is. So
// it's safe to call with no event, twice in a row, or after the operator was
// down for an hour. That property is the reason operators are reliable, and
// it's why there's no "handle update vs handle create" branching anywhere here.
package controller

import (
	"context"
	"fmt"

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
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	plinthv1alpha1 "github.com/asif/plinth/api/v1alpha1"
)

// AppReconciler reconciles an App object.
type AppReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// ActivatorService is the cluster DNS name a scale-to-zero App's front-door
	// Service is aliased to. Injected from a flag so it isn't baked into the
	// binary.
	ActivatorService string
}

//+kubebuilder:rbac:groups=plinth.dev,resources=apps,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=plinth.dev,resources=apps/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile drives the App toward its desired state.
func (r *AppReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var app plinthv1alpha1.App
	if err := r.Get(ctx, req.NamespacedName, &app); err != nil {
		// Gone. Everything we created is owned by the App, so the garbage
		// collector tears it down for us — there's nothing to do here.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if err := r.reconcileAll(ctx, &app); err != nil {
		logger.Error(err, "reconcile failed")
		if r.Recorder != nil {
			r.Recorder.Event(&app, corev1.EventTypeWarning, "ReconcileFailed", err.Error())
		}
		// Best-effort status write so the failure is visible on the object, then
		// return the error to requeue with backoff.
		_ = r.updateStatus(ctx, &app, err)
		return ctrl.Result{}, err
	}

	if err := r.updateStatus(ctx, &app, nil); err != nil {
		// A conflict here just means someone else wrote the App; requeue and
		// recompute rather than clobbering them.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{}, nil
}

// reconcileAll runs every child reconciler. They're independent, so on the
// first error we stop and return it — the requeue will retry the whole set, and
// because each step is idempotent, redoing the ones that already succeeded
// costs nothing.
func (r *AppReconciler) reconcileAll(ctx context.Context, app *plinthv1alpha1.App) error {
	if err := r.reconcileDeployment(ctx, app); err != nil {
		return fmt.Errorf("deployment: %w", err)
	}
	if err := r.reconcileService(ctx, app); err != nil {
		return fmt.Errorf("service: %w", err)
	}
	if err := r.reconcileAutoscaling(ctx, app); err != nil {
		return fmt.Errorf("hpa: %w", err)
	}
	if err := r.reconcilePDB(ctx, app); err != nil {
		return fmt.Errorf("pdb: %w", err)
	}
	if err := r.reconcileNetworkPolicy(ctx, app); err != nil {
		return fmt.Errorf("networkpolicy: %w", err)
	}
	if _, err := r.reconcileServiceMonitor(ctx, app); err != nil {
		return fmt.Errorf("servicemonitor: %w", err)
	}
	return nil
}

// updateStatus recomputes the App's status from the live Deployment and writes
// it back. reconcileErr, when non-nil, flips Ready to False with the reason —
// so a failure shows up in `kubectl get app` and `kubectl describe`, not just
// in the operator's logs where nobody's looking at 2am.
func (r *AppReconciler) updateStatus(ctx context.Context, app *plinthv1alpha1.App, reconcileErr error) error {
	var dep appsv1.Deployment
	depFound := true
	if err := r.Get(ctx, types.NamespacedName{Name: app.Name, Namespace: app.Namespace}, &dep); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		depFound = false
	}

	app.Status.ObservedGeneration = app.Generation
	app.Status.Mode = modeOf(app)
	app.Status.Address = fmt.Sprintf("%s.%s.svc.cluster.local:%d", app.Name, app.Namespace, app.Spec.Port)
	if depFound {
		app.Status.Replicas = dep.Status.ReadyReplicas
	} else {
		app.Status.Replicas = 0
	}

	ready, progressing := r.computeConditions(app, &dep, depFound, reconcileErr)
	apimeta.SetStatusCondition(&app.Status.Conditions, ready)
	apimeta.SetStatusCondition(&app.Status.Conditions, progressing)

	return r.Status().Update(ctx, app)
}

func modeOf(app *plinthv1alpha1.App) string {
	switch {
	case app.Spec.ScaleToZero != nil:
		return "ScaleToZero"
	case app.Spec.Autoscaling != nil:
		return "Autoscaled"
	default:
		return "Static"
	}
}

// computeConditions is the one place the "is this App healthy?" question gets
// answered, so the rules live together where they can be read at a glance.
func (r *AppReconciler) computeConditions(
	app *plinthv1alpha1.App, dep *appsv1.Deployment, depFound bool, reconcileErr error,
) (ready, progressing metav1.Condition) {
	gen := app.Generation
	ready = metav1.Condition{Type: plinthv1alpha1.ConditionReady, ObservedGeneration: gen}
	progressing = metav1.Condition{Type: plinthv1alpha1.ConditionProgressing, ObservedGeneration: gen, Status: metav1.ConditionFalse, Reason: "Settled", Message: "no rollout in progress"}

	if reconcileErr != nil {
		ready.Status = metav1.ConditionFalse
		ready.Reason = "ReconcileFailed"
		ready.Message = reconcileErr.Error()
		return ready, progressing
	}
	if !depFound {
		ready.Status = metav1.ConditionFalse
		ready.Reason = "AwaitingDeployment"
		ready.Message = "Deployment not created yet"
		progressing.Status = metav1.ConditionTrue
		progressing.Reason = "Creating"
		progressing.Message = "creating workload"
		return ready, progressing
	}

	avail := dep.Status.AvailableReplicas

	// A scale-to-zero App is "ready" whether it's serving or parked at zero —
	// parked means "ready to be woken", which is the whole point. Treating zero
	// pods as NotReady would make every idle service look broken.
	if app.Spec.ScaleToZero != nil {
		ready.Status = metav1.ConditionTrue
		if avail > 0 {
			ready.Reason = "Available"
			ready.Message = fmt.Sprintf("%d pod(s) serving", avail)
		} else {
			ready.Reason = "ScaledToZero"
			ready.Message = "idle; activator will wake on the next request"
		}
		return ready, progressing
	}

	floor := effectiveFloor(app)
	switch {
	case floor == 0:
		// replicas: 0 on a non-STZ App is "intentionally stopped".
		ready.Status = metav1.ConditionTrue
		ready.Reason = "Stopped"
		ready.Message = "scaled to zero by spec.replicas"
	case avail >= floor:
		ready.Status = metav1.ConditionTrue
		ready.Reason = "Available"
		ready.Message = fmt.Sprintf("%d/%d pod(s) available", avail, floor)
	default:
		ready.Status = metav1.ConditionFalse
		ready.Reason = "InsufficientReplicas"
		ready.Message = fmt.Sprintf("%d/%d pod(s) available", avail, floor)
	}

	// Progressing tracks an in-flight rollout: fewer up-to-date or available
	// pods than the Deployment currently wants.
	if dep.Spec.Replicas != nil {
		want := *dep.Spec.Replicas
		if dep.Status.UpdatedReplicas < want || avail < want {
			progressing.Status = metav1.ConditionTrue
			progressing.Reason = "RollingOut"
			progressing.Message = fmt.Sprintf("%d/%d updated, %d available", dep.Status.UpdatedReplicas, want, avail)
		}
	}
	return ready, progressing
}

// SetupWithManager registers the reconciler and tells controller-runtime which
// owned objects to watch. The Owns() calls are what make this self-healing: if
// someone kubectl-deletes the Deployment, the owner-reference points back at the
// App, the watch fires, and we put it right back. Try that with a CI pipeline
// that only runs on git push.
func (r *AppReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&plinthv1alpha1.App{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&autoscalingv2.HorizontalPodAutoscaler{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Named("app").
		Complete(r)
}
