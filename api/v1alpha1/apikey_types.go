package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AnnotationManagedBy marks an object as declared in Git. With the value
// ManagedByGitOps the object is read-only for the portal and the public
// API: writes are refused with 409 Conflict and a hint to change the Git
// source instead. Flux (or Argo CD) remains the only writer of its spec.
const (
	AnnotationManagedBy = "ai.aenix.io/managed-by"
	ManagedByGitOps     = "gitops"
)

// FinalizerAPIKey is put on APIKey objects so that deletion revokes the key
// in the key store before the object goes away.
const FinalizerAPIKey = "ai.aenix.io/apikey"

// APIKeyOwner is who the key acts for. Usage is attributed to it.
type APIKeyOwner struct {
	// +kubebuilder:default=service
	// +kubebuilder:validation:Enum=user;service
	Kind string `json:"kind,omitempty"`
	// Name is the Keycloak subject of a user or the name of a service
	// client.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// APIKeyLimits are per-key gateway limits; unset means the tenant default.
type APIKeyLimits struct {
	// +optional
	// +kubebuilder:validation:Minimum=1
	RequestsPerMinute *int32 `json:"requestsPerMinute,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	TokensPerMinute *int64 `json:"tokensPerMinute,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	MaxConcurrency *int32 `json:"maxConcurrency,omitempty"`
}

// SecretTarget is where the controller writes generated key material. The
// material is written once, only there, and never appears in status, logs
// or the database.
type SecretTarget struct {
	// Cluster selects the management cluster or the tenant's workload
	// cluster (ComputePlane or AEP app cluster).
	// +kubebuilder:default=management
	// +kubebuilder:validation:Enum=management;workload
	Cluster string `json:"cluster,omitempty"`
	// Namespace defaults to the APIKey namespace on the management cluster.
	// On the management cluster only the APIKey namespace is allowed.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Key in the Secret's data.
	// +kubebuilder:default=OPENAI_API_KEY
	Key string `json:"key,omitempty"`
}

// ExternalSecretRef points at a Secret in the APIKey namespace whose value
// is the key material, provisioned by an external secret store (External
// Secrets Operator, OpenBao). The controller reads it, stores only the
// HMAC, and re-hashes when the Secret changes (rotation).
type ExternalSecretRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// APIKeySpec declares a gateway key. The tenant is the namespace.
// +kubebuilder:validation:XValidation:rule="has(self.secretTarget) != has(self.externalSecretRef)",message="exactly one of secretTarget or externalSecretRef must be set"
// +kubebuilder:validation:XValidation:rule="has(self.secretTarget) == has(oldSelf.secretTarget)",message="the key material source is immutable; create a new APIKey"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.agentPolicy) || (has(self.agentPolicy) && self.agentPolicy == oldSelf.agentPolicy)",message="an agent-bound key cannot be detached or reassigned; issue a new key"
type APIKeySpec struct {
	// AgentPolicy confines this key to one agent route, even if its policy is deleted.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	AgentPolicy string `json:"agentPolicy,omitempty"`

	Owner APIKeyOwner `json:"owner"`
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Project string `json:"project,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Component string `json:"component,omitempty"`
	// AISystem registers the key under an AEP AISystem; keys outside any
	// AI system show up as shadow AI.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	AISystem string `json:"aisystem,omitempty"`
	// AllowedModels are gateway model names; empty allows every model
	// visible to the tenant.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	// +listType=set
	AllowedModels []string `json:"allowedModels,omitempty"`
	// +optional
	Limits APIKeyLimits `json:"limits,omitempty"`
	// +optional
	Budget *Budget `json:"budget,omitempty"`
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// AllowedCIDRs restricts source addresses; empty allows any.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	AllowedCIDRs []string `json:"allowedCIDRs,omitempty"`
	// +optional
	SecretTarget *SecretTarget `json:"secretTarget,omitempty"`
	// +optional
	ExternalSecretRef *ExternalSecretRef `json:"externalSecretRef,omitempty"`
}

// APIKeyPhase is the lifecycle of a declared key.
// +kubebuilder:validation:Enum=Pending;Active;Expired;Failed
type APIKeyPhase string

const (
	APIKeyPending APIKeyPhase = "Pending"
	APIKeyActive  APIKeyPhase = "Active"
	APIKeyExpired APIKeyPhase = "Expired"
	APIKeyFailed  APIKeyPhase = "Failed"
)

// APIKey condition types.
const (
	// ConditionSynced: the key store row matches the spec.
	ConditionSynced = "Synced"
	// ConditionSecretWritten: the target Secret holds the material.
	ConditionSecretWritten = "SecretWritten"
)

// APIKeyStatus is written by the controller. It never contains material.
type APIKeyStatus struct {
	// +optional
	Phase APIKeyPhase `json:"phase,omitempty"`
	// KeyID is the key store id; usage events carry it.
	// +optional
	KeyID string `json:"keyID,omitempty"`
	// Prefix is the public start of the key, for recognising it.
	// +optional
	Prefix string `json:"prefix,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=aikey
// +kubebuilder:printcolumn:name="Owner",type="string",JSONPath=".spec.owner.name"
// +kubebuilder:printcolumn:name="Prefix",type="string",JSONPath=".status.prefix"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Expires",type="date",JSONPath=".spec.expiresAt"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// APIKey declares a gateway key from Git. The controller syncs it into the
// key store and writes generated material only into spec.secretTarget.
// Keys created through the API or portal stay in the key store only and
// can be exported as APIKey manifests without material.
type APIKey struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   APIKeySpec   `json:"spec"`
	Status APIKeyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// APIKeyList contains a list of APIKey.
type APIKeyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []APIKey `json:"items"`
}

func init() {
	SchemeBuilder.Register(&APIKey{}, &APIKeyList{})
}
