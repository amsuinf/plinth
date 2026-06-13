// Package webhook holds the admission webhooks for App: a defaulter that fills
// in the things the CRD schema can't, and a validator that rejects the configs
// that would compile fine but behave badly. Catching these at admission means
// the bad App never gets stored, so the operator only ever reconciles specs
// that already make sense — the reconcile loop doesn't have to re-litigate
// validity on every pass.
package webhook

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	plinthv1alpha1 "github.com/asif/plinth/api/v1alpha1"
)

var weblog = logf.Log.WithName("app-webhook")

// SetupAppWebhookWithManager registers both webhooks for the App type.
func SetupAppWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(&plinthv1alpha1.App{}).
		WithDefaulter(&AppDefaulter{}).
		WithValidator(&AppValidator{}).
		Complete()
}

//+kubebuilder:webhook:path=/mutate-plinth-dev-v1alpha1-app,mutating=true,failurePolicy=fail,sideEffects=None,groups=plinth.dev,resources=apps,verbs=create;update,versions=v1alpha1,name=mapp.plinth.dev,admissionReviewVersions=v1

// AppDefaulter fills in defaults that the OpenAPI schema can't express.
type AppDefaulter struct{}

var _ admission.CustomDefaulter = &AppDefaulter{}

func (d *AppDefaulter) Default(_ context.Context, obj runtime.Object) error {
	app, ok := obj.(*plinthv1alpha1.App)
	if !ok {
		return fmt.Errorf("expected an App, got %T", obj)
	}

	// Most scalar defaults (port, replicas, idleAfter…) ride on the +default
	// markers in the CRD and the apiserver applies them. Resources can't be
	// defaulted that way — an empty ResourceRequirements is a structurally valid
	// value the apiserver won't touch — so we fill it here. The point is QoS: a
	// pod with no requests lands in BestEffort and is first in line for eviction
	// under memory pressure. A small request bumps it to Burstable.
	if app.Spec.Resources.Requests == nil && app.Spec.Resources.Limits == nil {
		app.Spec.Resources = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("50m"),
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
			// Memory limit but no CPU limit on purpose: a memory limit is a hard
			// safety bound (OOM the offender, protect the node), while a CPU
			// limit just throttles you below capacity you could otherwise use.
			// Request CPU, limit memory — the modern default.
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		}
		weblog.V(1).Info("defaulted resources", "app", app.Name)
	}
	return nil
}

//+kubebuilder:webhook:path=/validate-plinth-dev-v1alpha1-app,mutating=false,failurePolicy=fail,sideEffects=None,groups=plinth.dev,resources=apps,verbs=create;update,versions=v1alpha1,name=vapp.plinth.dev,admissionReviewVersions=v1

// AppValidator rejects specs that are structurally legal but operationally
// wrong — the stuff a JSON schema can't catch.
type AppValidator struct{}

var _ admission.CustomValidator = &AppValidator{}

func (v *AppValidator) ValidateCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	return v.validate(obj)
}

func (v *AppValidator) ValidateUpdate(_ context.Context, _, newObj runtime.Object) (admission.Warnings, error) {
	return v.validate(newObj)
}

func (v *AppValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil // nothing to check on the way out
}

func (v *AppValidator) validate(obj runtime.Object) (admission.Warnings, error) {
	app, ok := obj.(*plinthv1alpha1.App)
	if !ok {
		return nil, fmt.Errorf("expected an App, got %T", obj)
	}

	var (
		errs     field.ErrorList
		warnings admission.Warnings
		spec     = field.NewPath("spec")
	)

	// 1. No floating image tags. A :latest (or untagged) image means the thing
	// running and the thing declared can drift apart silently, which defeats
	// the entire point of having a declarative spec. Digests and real tags only.
	if err := checkImageRef(app.Spec.Image); err != nil {
		errs = append(errs, field.Invalid(spec.Child("image"), app.Spec.Image, err.Error()))
	}

	// 2. Scale-to-zero and an HPA are mutually exclusive. An HPA's floor is 1,
	// so it would immediately fight the activator's attempts to reach 0. Pick
	// one autoscaling story.
	if app.Spec.ScaleToZero != nil && app.Spec.Autoscaling != nil {
		errs = append(errs, field.Forbidden(spec.Child("scaleToZero"),
			"scaleToZero and autoscaling can't both be set — an HPA can't scale to zero"))
	}

	// 3. HPA bounds have to make sense.
	if as := app.Spec.Autoscaling; as != nil && as.MinReplicas > as.MaxReplicas {
		errs = append(errs, field.Invalid(spec.Child("autoscaling", "minReplicas"),
			as.MinReplicas, "minReplicas can't exceed maxReplicas"))
	}

	// 4. A health path, if given, has to be a path.
	if hp := app.Spec.HealthPath; hp != "" && !strings.HasPrefix(hp, "/") {
		errs = append(errs, field.Invalid(spec.Child("healthPath"), hp, "must start with '/'"))
	}

	// Not an error, but worth saying out loud: scale-to-zero on a TCP probe is a
	// foot-gun. The pod can pass the probe (port open) a beat before the app is
	// actually ready, and the activator will proxy the held request straight
	// into that gap. An HTTP healthPath closes it.
	if app.Spec.ScaleToZero != nil && app.Spec.HealthPath == "" {
		warnings = append(warnings,
			"scaleToZero without healthPath uses a TCP probe; set healthPath for a real readiness signal on cold start")
	}

	if len(errs) > 0 {
		return warnings, apierrors.NewInvalid(
			schema.GroupKind{Group: "plinth.dev", Kind: "App"}, app.Name, errs)
	}
	return warnings, nil
}

// checkImageRef enforces "pinned, and not :latest". A digest is ideal; a
// concrete tag is acceptable; latest or untagged is not.
func checkImageRef(image string) error {
	if image == "" {
		return fmt.Errorf("image is required")
	}
	if strings.Contains(image, "@sha256:") {
		return nil // pinned by digest — the best case
	}
	// Look for the tag only in the last path segment, so a registry host:port
	// (e.g. registry.local:5000/app) isn't mistaken for a tag.
	name := image
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	colon := strings.LastIndex(name, ":")
	if colon < 0 {
		return fmt.Errorf("image must include a tag or digest (got %q)", image)
	}
	switch tag := name[colon+1:]; tag {
	case "":
		return fmt.Errorf("image has an empty tag")
	case "latest":
		return fmt.Errorf("the :latest tag is not allowed — pin a real version or a digest")
	}
	return nil
}
