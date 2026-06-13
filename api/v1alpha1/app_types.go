package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AppSpec is the entire contract an app team has to fill in. The design rule I
// held myself to: if a field has a sane default that ~95% of services want, it
// doesn't belong in the spec. What's left is the genuinely per-app stuff. An
// App that's nothing but an `image` is a valid, production-shaped service.
type AppSpec struct {
	// Image is the container image to run, tag included. A floating tag like
	// :latest is rejected by the webhook — if you can't tell what's deployed
	// from what's declared, GitOps is lying to you.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// Port is the TCP port the container serves on. Everything keys off this
	// one number: the Service, the probes, the metrics scrape.
	// +kubebuilder:default=8080
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// Replicas is the baseline pod count when traffic is steady. It's the
	// floor, not a ceiling — Autoscaling can raise it. Ignored entirely when
	// ScaleToZero is set, because that path is driven by traffic, not a number.
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// HealthPath, if set, switches the probes from a bare TCP check to an HTTP
	// GET against this path. Leaving it empty is fine — a plain TCP probe works
	// for anything that opens a socket, which is the only thing the platform
	// can assume about an arbitrary image. Set it and you get real health
	// semantics (a wedged process that still holds the port gets restarted).
	// +optional
	HealthPath string `json:"healthPath,omitempty"`

	// Resources is the usual requests/limits block. If you leave it empty the
	// webhook fills in a modest default so your pod lands in the Burstable QoS
	// class instead of BestEffort — BestEffort pods are the first thing the
	// kubelet evicts under pressure, and "my service died and I never asked for
	// any memory" is a bad way to find that out.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Env is plain environment variables. Anything secret should come in
	// through EnvFrom referencing a Secret, not be pasted here.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// EnvFrom pulls whole ConfigMaps/Secrets into the environment. This is the
	// supported way to wire in credentials — the operator never copies secret
	// material, it just references it.
	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// Autoscaling, when present, attaches a CPU-based HorizontalPodAutoscaler.
	// Mutually exclusive with ScaleToZero (an HPA can't target zero; that's the
	// activator's job), and the webhook enforces that.
	// +optional
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	// ScaleToZero turns this into a scale-from-zero service: after IdleAfter
	// with no traffic it drops to zero pods, and the platform's activator wakes
	// it on the next request (holding that request until a pod is ready). This
	// is for the long tail of internal services that are idle 90% of the day
	// and shouldn't be billing you for a pod that does nothing.
	// +optional
	ScaleToZero *ScaleToZeroSpec `json:"scaleToZero,omitempty"`
}

// AutoscalingSpec is a thin, opinionated front for a CPU HPA. I left memory and
// custom metrics out on purpose — CPU covers the common case, and exposing
// every HPA knob would defeat the point of having a paved road at all.
type AutoscalingSpec struct {
	// +kubebuilder:validation:Minimum=1
	MinReplicas int32 `json:"minReplicas"`
	// +kubebuilder:validation:Minimum=1
	MaxReplicas int32 `json:"maxReplicas"`

	// TargetCPUUtilization is the average CPU percent the HPA aims to hold.
	// +kubebuilder:default=80
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	TargetCPUUtilization int32 `json:"targetCPUUtilization,omitempty"`
}

// ScaleToZeroSpec configures the from-zero behaviour.
type ScaleToZeroSpec struct {
	// IdleAfter is how long with no requests before the service scales to zero.
	// +kubebuilder:default="5m"
	// +optional
	IdleAfter metav1.Duration `json:"idleAfter,omitempty"`

	// WakeReplicas is how many pods to bring up on the first request after a
	// cold start. Usually 1; bump it if a single pod can't absorb the burst
	// that tends to arrive right when something wakes a sleepy service.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	WakeReplicas int32 `json:"wakeReplicas,omitempty"`
}

// Condition types the operator sets on an App. These follow the metav1
// convention so `kubectl wait --for=condition=Ready` just works.
const (
	// ConditionReady is true when the underlying Deployment has the pods it's
	// supposed to (or is legitimately parked at zero for a scale-to-zero app).
	ConditionReady = "Ready"
	// ConditionProgressing is true while a rollout is mid-flight.
	ConditionProgressing = "Progressing"
)

// AppStatus is what the operator writes back. Nothing in here is user-editable;
// it's the operator's report on reality.
type AppStatus struct {
	// ObservedGeneration is the spec generation this status was computed from.
	// If it lags metadata.generation, the operator hasn't caught up yet — this
	// is how you tell "Ready=true but stale" from "actually reconciled".
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Mode is a human-readable summary of how this App is being run:
	// Static, Autoscaled, or ScaleToZero. Surfaced as a printer column because
	// "why does this have zero pods" is answered fastest by "it's ScaleToZero".
	// +optional
	Mode string `json:"mode,omitempty"`

	// Replicas is the number of ready pods the operator last observed.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// Address is the in-cluster DNS name this App answers on. Printed so you
	// can copy-paste it into a curl without going to dig for the Service name.
	// +optional
	Address string `json:"address,omitempty"`

	// Conditions follow the standard Ready/Progressing pattern.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=app;apps,categories=plinth
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.image`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.status.mode`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.replicas`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.address`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// App is a single deployable service. Apply one of these and the operator
// builds the Deployment, Service, autoscaling, PodDisruptionBudget,
// NetworkPolicy and metrics wiring around it — hardened by default, so the
// easy path and the secure path are the same path.
type App struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AppSpec   `json:"spec,omitempty"`
	Status AppStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AppList contains a list of App.
type AppList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []App `json:"items"`
}

func init() {
	SchemeBuilder.Register(&App{}, &AppList{})
}
