package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// GuardrailAction determines how a detected entity is handled.
// +kubebuilder:validation:Enum=allow;mask;block
type GuardrailAction string

// AIGuardrailsSpec binds a tenant-local model to a policy. Ambiguous bindings
// are rejected by the service. Only the platform/change service may write these.
type AIGuardrailsSpec struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Model string `json:"model"`
	// +kubebuilder:validation:Enum=prod;nonprod
	Tier string `json:"tier"`
	// AISystem is the tenant-local system name, never a client-provided key name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	AISystem string `json:"aiSystem"`
	// +kubebuilder:validation:MaxProperties=16
	PII map[string]GuardrailAction `json:"pii"`
	// +kubebuilder:default=block
	// +kubebuilder:validation:Enum=block;allow
	Injection GuardrailAction `json:"injection,omitempty"`
	// +kubebuilder:default=1000
	// +kubebuilder:validation:Minimum=50
	// +kubebuilder:validation:Maximum=2000
	TimeoutMillis int `json:"timeoutMillis,omitempty"`
	// +kubebuilder:default=5000
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:validation:Maximum=30000
	StreamMillis int `json:"streamMillis,omitempty"`
}

// AIGuardrails is the GitOps source of filtering policy.
// +kubebuilder:object:root=true
type AIGuardrails struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AIGuardrailsSpec `json:"spec"`
}

// AIGuardrailsList contains inspection policy objects.
// +kubebuilder:object:root=true
type AIGuardrailsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AIGuardrails `json:"items"`
}

func init() { SchemeBuilder.Register(&AIGuardrails{}, &AIGuardrailsList{}) }
