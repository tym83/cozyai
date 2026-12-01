package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SandboxRuntime is the container runtime of sandboxes.
// +kubebuilder:validation:Enum=runc;gvisor
type SandboxRuntime string

// WarmPool keeps ready sandboxes. It counts against the tenant quota and
// is billed at the reserve rate; it never grows beyond the quota.
// +kubebuilder:validation:XValidation:rule="self.size <= 256",message="warm pool size is at most 256"
type WarmPool struct {
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	Size int32 `json:"size"`
	// ReplenishPerMinute limits how fast the pool refills.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	ReplenishPerMinute int32 `json:"replenishPerMinute,omitempty"`
}

// SandboxEgress lists the only destinations sandboxes may reach. Gateway,
// Kubernetes API, metadata addresses and other sandboxes are always denied.
type SandboxEgress struct {
	// AllowedDomains are FQDNs or "*.domain" patterns.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	AllowedDomains []string `json:"allowedDomains,omitempty"`
}

// SandboxPoolSpec describes agent sandboxes built on
// kubernetes-sigs/agent-sandbox in the tenant's workload cluster.
type SandboxPoolSpec struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Image string `json:"image"`
	// +kubebuilder:default={cpu: "1", memory: "2Gi"}
	Resources CPURequest `json:"resources,omitempty"`
	// +optional
	WarmPool WarmPool `json:"warmPool,omitempty"`
	// +optional
	Egress SandboxEgress `json:"egress,omitempty"`
	// IdleTimeout deletes a sandbox without API calls for this long.
	// +kubebuilder:default="15m"
	IdleTimeout metav1.Duration `json:"idleTimeout,omitempty"`
	// MaxLifetime deletes a sandbox this long after it was handed out.
	// +kubebuilder:default="24h"
	MaxLifetime metav1.Duration `json:"maxLifetime,omitempty"`
	// Runtime gvisor is accepted only once the node image ships the gVisor
	// extension; until then the controller reports it in a condition.
	// +kubebuilder:default=runc
	Runtime SandboxRuntime `json:"runtime,omitempty"`
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// SandboxPoolStatus is written by the controller.
type SandboxPoolStatus struct {
	// +optional
	Warm int32 `json:"warm,omitempty"`
	// +optional
	Active int32 `json:"active,omitempty"`
	// +optional
	Workload WorkloadRef `json:"workload,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=aisbx
// +kubebuilder:printcolumn:name="Warm",type="integer",JSONPath=".status.warm"
// +kubebuilder:printcolumn:name="Active",type="integer",JSONPath=".status.active"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// SandboxPool is a pool of isolated code-execution sandboxes for agents.
type SandboxPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SandboxPoolSpec   `json:"spec"`
	Status SandboxPoolStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// SandboxPoolList contains a list of SandboxPool.
type SandboxPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxPool `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SandboxPool{}, &SandboxPoolList{})
}
