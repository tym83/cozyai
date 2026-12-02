// Package v1alpha1 contains the ai.aenix.io/v1alpha1 API: the model catalog,
// inference and serverless endpoints, GPU pods, network volumes, agent
// sandboxes, the GPUClass shim and the metering policy types.
//
// Field ownership (DESIGN §3.6): Flux owns every object of this group and its
// spec through the thin Cozystack application chart. The platform controller
// owns status and every object it creates in workload clusters; the meter owns
// UsagePolicy status and the usage-suspension annotation.
//
// +kubebuilder:object:generate=true
// +groupName=ai.aenix.io
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is the group and version of this API.
	GroupVersion = schema.GroupVersion{Group: "ai.aenix.io", Version: "v1alpha1"}

	// SchemeBuilder registers the types of this API with a runtime scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the types of this API to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
