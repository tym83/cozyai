package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// MCPServerSpec registers a security-reviewed upstream. Only security operators
// should have write access: registration grants network and delegation authority.
type MCPServerSpec struct {
	// +kubebuilder:validation:Pattern=`^https://`
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`
	// +kubebuilder:validation:MinLength=1
	Audience string `json:"audience"`
	// Tools is an exact allowlist; discovery cannot expand it.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=128
	// +listType=set
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_.-]{1,128}$`
	Tools []string `json:"tools"`
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// +kubebuilder:object:root=true
// MCPServer is a tenant-local GitOps registry entry.
type MCPServer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MCPServerSpec `json:"spec"`
}

// +kubebuilder:object:root=true
type MCPServerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MCPServer `json:"items"`
}

type ToolGrant struct {
	// +kubebuilder:validation:MinLength=1
	Server string `json:"server"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=128
	// +listType=set
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_.-]{1,128}$`
	Tools []string `json:"tools"`
}

// AgentBinding binds an authenticated key or OIDC subject to exact tools. Grants
// never compose across bindings, preventing privilege unions between keys.
type AgentBinding struct {
	// KeyID is the runtime APIKey ID, or the stable oidc-<sha256> gateway identity.
	// +kubebuilder:validation:MinLength=1
	KeyID string `json:"keyID"`
	// +kubebuilder:validation:MaxItems=128
	Tools []ToolGrant `json:"tools,omitempty"`
}

// AgentModelRoute is ordered: only transient errors permit the next target.
type AgentModelRoute struct {
	// +kubebuilder:validation:Enum=internal;azure;bedrock
	Provider string `json:"provider"`
	// URL is the complete chat-completions URL, or Bedrock Converse URL.
	// +kubebuilder:validation:Pattern=`^https://`
	URL string `json:"url"`
	// +kubebuilder:validation:MinLength=1
	Model      string            `json:"model"`
	Credential ExternalSecretRef `json:"credential"`
	// +optional
	// +kubebuilder:validation:MaxItems=4
	// +listType=set
	AllowedClassifications []DataClassification `json:"allowedClassifications,omitempty"`
}

// +kubebuilder:validation:Enum=public;internal;confidential;restricted
type DataClassification string

type AgentPolicySpec struct {
	// Suspended is the kill switch; read directly from the API on every call.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
	// Classification is a floor: requests cannot downgrade it.
	Classification DataClassification `json:"classification"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100000
	RequestsPerMinute int64 `json:"requestsPerMinute"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=128
	// +listType=map
	// +listMapKey=keyID
	Bindings []AgentBinding `json:"bindings"`
	// +optional
	// +kubebuilder:validation:MaxItems=8
	Routes []AgentModelRoute `json:"routes,omitempty"`
	// SystemPrompt is trusted operator-controlled instruction text. Client and RAG
	// content can never populate a system/developer message.
	// +optional
	// +kubebuilder:validation:MaxLength=16384
	SystemPrompt string `json:"systemPrompt,omitempty"`
}

// +kubebuilder:object:root=true
// AgentPolicy is both the agent identity and its least-privilege policy.
type AgentPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AgentPolicySpec `json:"spec"`
}

// +kubebuilder:object:root=true
type AgentPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MCPServer{}, &MCPServerList{}, &AgentPolicy{}, &AgentPolicyList{})
}
