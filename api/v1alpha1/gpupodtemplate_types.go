package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TemplateEnv is a template variable. Templates never carry secrets; a pod
// adds its own secret variables.
type TemplateEnv struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	Name string `json:"name"`
	// +optional
	Value string `json:"value,omitempty"`
}

// GPUPodTemplateSpec is one immutable version of a pod template. A new
// version is a new object with the same id; GPUPods pin id and version, and
// both are written into every usage interval of the pod.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a template version is immutable; create a new version"
type GPUPodTemplateSpec struct {
	// ID groups the versions of one template.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	ID string `json:"id"`
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z][0-9A-Za-z.+-]{0,63}$`
	Version string `json:"version"`
	// +kubebuilder:validation:MaxLength=256
	DisplayName string `json:"displayName"`
	// +optional
	// +kubebuilder:validation:MaxLength=4096
	Description string `json:"description,omitempty"`
	// Image must be pinned by digest.
	// +kubebuilder:validation:Pattern=`^[^@\s]+@sha256:[0-9a-f]{64}$`
	Image string `json:"image"`
	// +optional
	// +listType=map
	// +listMapKey=port
	// +kubebuilder:validation:MaxItems=16
	Ports []PodPort `json:"ports,omitempty"`
	// +optional
	// +listType=atomic
	Command []string `json:"command,omitempty"`
	// +optional
	// +listType=atomic
	Args []string `json:"args,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Env []TemplateEnv `json:"env,omitempty"`
	// +optional
	ContainerDisk *resource.Quantity `json:"containerDisk,omitempty"`
	// VolumeMountPath is where a network volume is mounted by default.
	// +optional
	VolumeMountPath string `json:"volumeMountPath,omitempty"`
	// RecommendedGPUClass is shown in the form as the default class.
	// +optional
	RecommendedGPUClass string `json:"recommendedGPUClass,omitempty"`
	// Author is credited for revenue share.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Author string `json:"author,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=aitemplate
// +kubebuilder:printcolumn:name="ID",type="string",JSONPath=".spec.id"
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".spec.version"
// +kubebuilder:printcolumn:name="Name",type="string",JSONPath=".spec.displayName"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// GPUPodTemplate is a provider catalog entry for GPU pods (Jupyter,
// ComfyUI, PyTorch and so on). The spec is immutable; the label
// ai.aenix.io/deprecated=true hides a version from new pods while running
// pods keep it.
type GPUPodTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GPUPodTemplateSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// GPUPodTemplateList contains a list of GPUPodTemplate.
type GPUPodTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUPodTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(&GPUPodTemplate{}, &GPUPodTemplateList{})
}
