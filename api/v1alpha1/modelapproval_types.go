package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ModelApprovalSpec admits one digest of one model. It is immutable:
// revoking is deleting, changing is a new approval. Tenants cannot write it;
// in the enterprise edition the AEP change service creates it, in the GPU
// cloud the controller creates it from the provider policy.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="ModelApproval spec is immutable"
type ModelApprovalSpec struct {
	Model ModelReference `json:"model"`
	// Digest is the approved Model status.digest.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Digest string `json:"digest"`
	// TrustRemoteCode allows code shipped with the model.
	// +optional
	TrustRemoteCode bool `json:"trustRemoteCode,omitempty"`
	// ApprovedBy is the approver identity (user or "policy/<name>").
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ApprovedBy string `json:"approvedBy"`
	// ChangeRequest is the AEP change request that produced this approval.
	// +optional
	ChangeRequest string `json:"changeRequest,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=4096
	Reason string `json:"reason,omitempty"`
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
}

// ModelApprovalStatus reports whether the approval currently applies.
type ModelApprovalStatus struct {
	// Valid is true when the digest matches the model and the approval has
	// not expired.
	// +optional
	Valid bool `json:"valid,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Model",type="string",JSONPath=".spec.model.name"
// +kubebuilder:printcolumn:name="Digest",type="string",JSONPath=".spec.digest",priority=1
// +kubebuilder:printcolumn:name="By",type="string",JSONPath=".spec.approvedBy"
// +kubebuilder:printcolumn:name="Valid",type="boolean",JSONPath=".status.valid"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ModelApproval admits a model digest for serving.
type ModelApproval struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelApprovalSpec   `json:"spec"`
	Status ModelApprovalStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ModelApprovalList contains a list of ModelApproval.
type ModelApprovalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelApproval `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ModelApproval{}, &ModelApprovalList{})
}
