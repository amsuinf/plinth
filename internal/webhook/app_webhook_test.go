package webhook

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	plinthv1alpha1 "github.com/asif/plinth/api/v1alpha1"
)

func TestCheckImageRef(t *testing.T) {
	cases := []struct {
		image   string
		wantErr bool
	}{
		{"ghcr.io/asif/echo:1.0.0", false},
		{"registry.local:5000/team/app:2.3.1", false}, // host:port must not be read as a tag
		{"app@sha256:0000000000000000000000000000000000000000000000000000000000000000", false},
		{"nginx:1.27", false},
		{"", true},
		{"nginx", true},                   // no tag
		{"nginx:latest", true},            // the forbidden one
		{"registry.local:5000/app", true}, // host:port, still no tag
		{"ghcr.io/asif/echo:", true},      // empty tag
	}
	for _, c := range cases {
		err := checkImageRef(c.image)
		if (err != nil) != c.wantErr {
			t.Errorf("checkImageRef(%q) error = %v, wantErr = %v", c.image, err, c.wantErr)
		}
	}
}

func baseApp() *plinthv1alpha1.App {
	return &plinthv1alpha1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default"},
		Spec:       plinthv1alpha1.AppSpec{Image: "ghcr.io/asif/echo:1.0.0", Port: 8080},
	}
}

func TestValidateRejectsBothScalingModes(t *testing.T) {
	v := &AppValidator{}
	app := baseApp()
	app.Spec.ScaleToZero = &plinthv1alpha1.ScaleToZeroSpec{WakeReplicas: 1}
	app.Spec.Autoscaling = &plinthv1alpha1.AutoscalingSpec{MinReplicas: 1, MaxReplicas: 3}

	if _, err := v.validate(app); err == nil {
		t.Error("expected an error when both scaleToZero and autoscaling are set")
	}
}

func TestValidateRejectsBadHPABounds(t *testing.T) {
	v := &AppValidator{}
	app := baseApp()
	app.Spec.Autoscaling = &plinthv1alpha1.AutoscalingSpec{MinReplicas: 5, MaxReplicas: 2}

	if _, err := v.validate(app); err == nil {
		t.Error("expected an error when minReplicas > maxReplicas")
	}
}

func TestValidateRejectsRelativeHealthPath(t *testing.T) {
	v := &AppValidator{}
	app := baseApp()
	app.Spec.HealthPath = "healthz" // missing leading slash

	if _, err := v.validate(app); err == nil {
		t.Error("expected an error for a healthPath without a leading slash")
	}
}

func TestValidateWarnsOnScaleToZeroWithoutHealthPath(t *testing.T) {
	v := &AppValidator{}
	app := baseApp()
	app.Spec.ScaleToZero = &plinthv1alpha1.ScaleToZeroSpec{WakeReplicas: 1}

	warnings, err := v.validate(app)
	if err != nil {
		t.Fatalf("valid App should not error: %v", err)
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, " "), "healthPath") {
		t.Errorf("expected a warning about healthPath, got %v", warnings)
	}
}

func TestDefaulterFillsResourcesForBurstableQoS(t *testing.T) {
	d := &AppDefaulter{}
	app := baseApp() // no resources set

	if err := d.Default(context.Background(), app); err != nil {
		t.Fatalf("Default: %v", err)
	}
	req := app.Spec.Resources.Requests
	if req.Cpu().IsZero() || req.Memory().IsZero() {
		t.Errorf("expected CPU and memory requests to be defaulted, got %v", req)
	}
	if app.Spec.Resources.Limits.Memory().IsZero() {
		t.Errorf("expected a memory limit to be defaulted")
	}
	// Deliberately no CPU limit (avoid throttling).
	if _, ok := app.Spec.Resources.Limits[corev1.ResourceCPU]; ok {
		t.Errorf("did not expect a CPU limit to be set")
	}
}

func TestDefaulterLeavesExplicitResourcesAlone(t *testing.T) {
	d := &AppDefaulter{}
	app := baseApp()
	app.Spec.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
	}
	if err := d.Default(context.Background(), app); err != nil {
		t.Fatalf("Default: %v", err)
	}
	if got := app.Spec.Resources.Requests.Cpu().String(); got != "250m" {
		t.Errorf("defaulter clobbered an explicit request: cpu = %s, want 250m", got)
	}
}
