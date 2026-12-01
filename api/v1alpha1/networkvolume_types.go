package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NetworkVolumeSpec is a read-write-many volume in the tenant's workload
// cluster, attachable to pods and serverless workers.
type NetworkVolumeSpec struct {
	// Size may grow but never shrink.
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="size must be positive"
	// +kubebuilder:validation:XValidation:rule="!quantity(string(self)).isLessThan(quantity(string(oldSelf)))",message="size cannot shrink"
	Size resource.Quantity `json:"size"`
	// StorageClass is a provider storage class with RWX access; empty means
	// the provider default. It is the storage class of the rate card.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storageClass is immutable"
	StorageClass string `json:"storageClass,omitempty"`
}

// NetworkVolumePhase is the lifecycle of a NetworkVolume.
// +kubebuilder:validation:Enum=Pending;Bound;Resizing;Failed
type NetworkVolumePhase string

const (
	VolumePending  NetworkVolumePhase = "Pending"
	VolumeBound    NetworkVolumePhase = "Bound"
	VolumeResizing NetworkVolumePhase = "Resizing"
	VolumeFailed   NetworkVolumePhase = "Failed"
)

// NetworkVolumeStatus is written by the controller.
type NetworkVolumeStatus struct {
	// +optional
	Phase NetworkVolumePhase `json:"phase,omitempty"`
	// +optional
	Capacity *resource.Quantity `json:"capacity,omitempty"`
	// +optional
	Workload WorkloadRef `json:"workload,omitempty"`
	// ClaimName is the PVC in the workload cluster.
	// +optional
	ClaimName string `json:"claimName,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=aivol
// +kubebuilder:printcolumn:name="Size",type="string",JSONPath=".spec.size"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// NetworkVolume is persistent shared storage billed by size for its whole
// lifetime.
type NetworkVolume struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NetworkVolumeSpec   `json:"spec"`
	Status NetworkVolumeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NetworkVolumeList contains a list of NetworkVolume.
type NetworkVolumeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkVolume `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NetworkVolume{}, &NetworkVolumeList{})
}
