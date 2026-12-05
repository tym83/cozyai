package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// PinnedImage is an immutable OCI image reference.
// +kubebuilder:validation:Pattern=`^.+@sha256:[0-9a-f]{64}$`
// +kubebuilder:validation:MaxLength=512
type PinnedImage string

// NotebookProfile exposes one approved image and GPU class to notebook users.
type NotebookProfile struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name  string      `json:"name"`
	Image PinnedImage `json:"image"`
	GPU   GPURequest  `json:"gpu"`
}

// NotebookOIDC contains public Keycloak settings. Credentials stay in a Secret
// in the application cluster, never in this object or a HelmRelease's values.
type NotebookOIDC struct {
	// +kubebuilder:validation:Pattern=`^https://[^?#]+$`
	// +kubebuilder:validation:MaxLength=512
	IssuerURL string `json:"issuerURL"`
	// +kubebuilder:validation:MinLength=1
	ClientID string `json:"clientID"`
	// Secret keys: client-secret and crypt-key (JupyterHub auth-state key).
	// +kubebuilder:validation:MinLength=1
	SecretName string `json:"secretName"`
	// AllowedGroups must contain Keycloak group paths with transitively expanded membership.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	AllowedGroups []string `json:"allowedGroups"`
}

// NotebookChart pins a chart from a platform-admin-managed HelmRepository in
// the application cluster. Tenant CRs cannot introduce arbitrary chart URLs.
type NotebookChart struct {
	// +kubebuilder:validation:MinLength=1
	RepositoryName string `json:"repositoryName"`
	// +kubebuilder:validation:Pattern=`^[0-9]+\.[0-9]+\.[0-9]+$`
	Version string `json:"version"`
}

// WorkbenchEgress explicitly permits an external service over TCP. DNS is
// separately allowed by the JupyterHub chart's network policy.
type WorkbenchEgress struct {
	// +kubebuilder:validation:MinLength=1
	CIDR string `json:"cidr"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// AINotebooksSpec configures the organization's JupyterHub.
type AINotebooksSpec struct {
	// HubEgress includes Keycloak and the workload Kubernetes API.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	HubEgress []WorkbenchEgress `json:"hubEgress,omitempty"`
	// UserEgress includes only the public gateway and approved data services.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	UserEgress []WorkbenchEgress `json:"userEgress,omitempty"`

	Chart NotebookChart `json:"chart"`
	OIDC  NotebookOIDC  `json:"oidc"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9.-]+$`
	Host string `json:"host"`
	// +kubebuilder:validation:MinLength=1
	TLSSecretName string `json:"tlsSecretName"`
	// GatewayURL is reachable over HTTPS from the application cluster.
	// +kubebuilder:validation:Pattern=`^https://[^?#]+/v1$`
	GatewayURL string `json:"gatewayURL"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=name
	Profiles   []NotebookProfile `json:"profiles"`
	HubImage   PinnedImage       `json:"hubImage"`
	ProxyImage PinnedImage       `json:"proxyImage"`
	// +kubebuilder:default=900
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=86400
	IdleSeconds int32 `json:"idleSeconds,omitempty"`
	// EncryptedStorageClass uses the organization's OpenBao-backed LUKS storage.
	// +kubebuilder:validation:MinLength=1
	EncryptedStorageClass string `json:"encryptedStorageClass"`
	// +kubebuilder:default="10Gi"
	StorageSize string `json:"storageSize,omitempty"`
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// WorkbenchStatus acknowledges readiness only after dependent workloads do.
type WorkbenchStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Workload WorkloadRef `json:"workload,omitempty"`
	// +optional
	URL string `json:"url,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// AINotebooks installs JupyterHub only in the organization application cluster.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type AINotebooks struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AINotebooksSpec `json:"spec"`
	Status            WorkbenchStatus `json:"status,omitempty"`
}

// AINotebooksList contains notebook configurations.
// +kubebuilder:object:root=true
type AINotebooksList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AINotebooks `json:"items"`
}

// KnowledgeSource contains only source identity and references to credentials.
type KnowledgeSource struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=s3;sharepoint;confluence;upload
	Kind string `json:"kind"`
	// URI is the allowlisted source location, never a presigned credential URL.
	// +kubebuilder:validation:MaxLength=2048
	URI string `json:"uri"`
	// +kubebuilder:validation:MinLength=1
	CredentialsSecretName string `json:"credentialsSecretName"`
}

// AIKnowledgeBaseSpec declares ingestion, embedding and source permissions.
// +kubebuilder:validation:XValidation:rule="self.embeddingModel == oldSelf.embeddingModel && self.dimensions == oldSelf.dimensions",message="embedding model and dimensions are immutable; create a new knowledge base"
type AIKnowledgeBaseSpec struct {
	// AnswerModel enables grounded answer generation through the gateway.
	// +optional
	// +kubebuilder:validation:MinLength=1
	AnswerModel string `json:"answerModel,omitempty"`

	// +kubebuilder:validation:MinLength=1
	AISystem string `json:"aiSystem"`
	// +kubebuilder:validation:MinLength=1
	EmbeddingModel string `json:"embeddingModel"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65536
	Dimensions int32 `json:"dimensions"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=name
	Sources []KnowledgeSource `json:"sources"`
	// SyncSeconds leaves room for ingestion and the hard 14-minute ACL expiry.
	// +kubebuilder:default=300
	// +kubebuilder:validation:Minimum=30
	// +kubebuilder:validation:Maximum=600
	SyncSeconds int32 `json:"syncSeconds,omitempty"`
	// +kubebuilder:default=1024
	// +kubebuilder:validation:Minimum=128
	// +kubebuilder:validation:Maximum=8192
	ChunkCharacters int32 `json:"chunkCharacters,omitempty"`
	// +kubebuilder:validation:MinLength=1
	GroundingModel string `json:"groundingModel"`
	// +kubebuilder:default=90
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	GroundingThresholdPercent int32 `json:"groundingThresholdPercent,omitempty"`
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// AIKnowledgeBase is the GitOps source of truth for a derived knowledge index.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type AIKnowledgeBase struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AIKnowledgeBaseSpec `json:"spec"`
	Status            WorkbenchStatus     `json:"status,omitempty"`
}

// AIKnowledgeBaseList contains knowledge configurations.
// +kubebuilder:object:root=true
type AIKnowledgeBaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AIKnowledgeBase `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AINotebooks{}, &AINotebooksList{}, &AIKnowledgeBase{}, &AIKnowledgeBaseList{})
}
