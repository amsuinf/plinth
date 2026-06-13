// Package v1alpha1 is the plinth.dev/v1alpha1 API: a single App kind that an
// application team fills in, and that the operator compiles into the dozen
// Kubernetes objects you'd otherwise copy-paste (and get subtly wrong).
//
// +kubebuilder:object:generate=true
// +groupName=plinth.dev
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "plinth.dev", Version: "v1alpha1"}

	// SchemeBuilder is used to add go types to the GroupVersionKind scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
