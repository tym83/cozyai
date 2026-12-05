package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// OrganizationModels selects catalog models. Names and selectors are ORed;
// an empty selection denies all models.
type OrganizationModels struct {
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	Names []string `json:"names,omitempty"`
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	Selectors []metav1.LabelSelector `json:"selectors,omitempty"`
}

// OrganizationModelRequirements defines required catalog evidence.
type OrganizationModelRequirements struct {
	// +optional
	RequireApproved bool `json:"requireApproved,omitempty"`
	// +optional
	RequireSigned bool `json:"requireSigned,omitempty"`
	// +kubebuilder:validation:Enum=minimal;limited;high
	MaxRiskClass string `json:"maxRiskClass"`
}

// OrganizationExternalProvider limits an external provider and its accepted data.
type OrganizationExternalProvider struct {
	// Name matches the gateway's configured provider name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=public;internal;confidential;restricted
	MaxDataClassification string `json:"maxDataClassification"`
}

// OrganizationGuardrails selects the named filter and its failure behavior.
type OrganizationGuardrails struct {
	// Policy names an AIGuardrails in this namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Policy string `json:"policy"`
	// +kubebuilder:validation:Enum=closed;open
	FailMode string `json:"failMode"`
}

// AIOrganizationPolicySpec defines admission, filtering and deployment requirements.
//
// +kubebuilder:validation:XValidation:rule="self.contentLogging == 'off' || has(self.guardrails)",message="content logging requires a named guardrails policy for AISystem attribution"
type AIOrganizationPolicySpec struct {
	AllowedModels     OrganizationModels            `json:"allowedModels"`
	ModelRequirements OrganizationModelRequirements `json:"modelRequirements"`
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	ExternalProviders []OrganizationExternalProvider `json:"externalProviders,omitempty"`
	// +optional
	Guardrails *OrganizationGuardrails `json:"guardrails,omitempty"`
	// +kubebuilder:validation:Enum=off;hashed;encrypted-full
	ContentLogging string `json:"contentLogging"`
	// +optional
	DedicatedGateway bool `json:"dedicatedGateway,omitempty"`
}

// AIOrganizationPolicyStatus reports gateway acknowledgement of the spec.
type AIOrganizationPolicyStatus struct {
	// ObservedGeneration is acknowledged by the gateway, never by a spec writer.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// AIOrganizationPolicy is the singleton policy of an organization tier tenant.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'default'",message="one organization policy per namespace: name must be default"
type AIOrganizationPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AIOrganizationPolicySpec `json:"spec"`
	// +optional
	Status AIOrganizationPolicyStatus `json:"status,omitempty"`
}

// AIOrganizationPolicyList contains organization policies.
//
// +kubebuilder:object:root=true
type AIOrganizationPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AIOrganizationPolicy `json:"items"`
}

func init() { SchemeBuilder.Register(&AIOrganizationPolicy{}, &AIOrganizationPolicyList{}) }
