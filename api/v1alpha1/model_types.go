package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ModelType distinguishes base models from adapters.
// +kubebuilder:validation:Enum=model;lora-adapter
type ModelType string

const (
	ModelTypeModel       ModelType = "model"
	ModelTypeLoRAAdapter ModelType = "lora-adapter"
)

// ModelFormat is the weight format. Only safetensors and gguf are allowed
// for LLM weights; onnx, xgboost and sklearn serve the triton backend.
// +kubebuilder:validation:Enum=safetensors;gguf;onnx;xgboost;sklearn
type ModelFormat string

// ModelTask is what the model is served for; it selects gateway routes.
// +kubebuilder:validation:Enum=text-generation;embedding;rerank;transcription;classification
type ModelTask string

// HuggingFaceSource downloads from Hugging Face or its mirror.
type HuggingFaceSource struct {
	// Repo is "<org>/<name>".
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=200
	Repo string `json:"repo"`
	// Revision is a commit SHA; branches and tags are refused so that the
	// download is reproducible.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{40}$`
	Revision string `json:"revision"`
	// TokenSecretRef holds a Hugging Face token for gated repositories.
	// +optional
	TokenSecretRef *SecretKeyRef `json:"tokenSecretRef,omitempty"`
}

// S3Source downloads from an S3 prefix.
type S3Source struct {
	// URL is s3://bucket/prefix.
	// +kubebuilder:validation:Pattern=`^s3://[a-z0-9][a-z0-9.-]{1,61}[a-z0-9](/.*)?$`
	URL string `json:"url"`
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// CredentialsSecretName names a Secret with AWS_ACCESS_KEY_ID and
	// AWS_SECRET_ACCESS_KEY.
	// +optional
	CredentialsSecretName string `json:"credentialsSecretName,omitempty"`
}

// OCISource pulls weights packaged as an OCI artifact (for example with
// ORAS or as a KServe modelcar) from a registry.
type OCISource struct {
	// Reference is "<registry>/<repository>@sha256:<digest>"; tags are
	// refused so that the download is reproducible.
	// +kubebuilder:validation:Pattern=`^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+@sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:MaxLength=512
	Reference string `json:"reference"`
	// PullSecretName names a Secret of type kubernetes.io/dockerconfigjson.
	// +optional
	PullSecretName string `json:"pullSecretName,omitempty"`
}

// ModelSource is where weights come from; exactly one member is set.
// +kubebuilder:validation:XValidation:rule="[has(self.huggingFace), has(self.s3), has(self.oci)].filter(x, x).size() == 1",message="exactly one source must be set"
type ModelSource struct {
	// +optional
	HuggingFace *HuggingFaceSource `json:"huggingFace,omitempty"`
	// +optional
	S3 *S3Source `json:"s3,omitempty"`
	// +optional
	OCI *OCISource `json:"oci,omitempty"`
}

// ModelSigning configures OpenSSF model-signing verification.
type ModelSigning struct {
	// Required refuses the model when no valid signature is found. It is
	// forced on in production tiers of the enterprise edition.
	// +optional
	Required bool `json:"required,omitempty"`
	// Identity is the expected signer identity (certificate SAN).
	// +optional
	Identity string `json:"identity,omitempty"`
	// Issuer is the expected OIDC issuer of the signing certificate.
	// +optional
	Issuer string `json:"issuer,omitempty"`
}

// ModelSpec describes a model or adapter in the catalog. The spec is
// immutable except for displayName and description: a new revision of
// weights is a new Model.
// +kubebuilder:validation:XValidation:rule="self.type == 'lora-adapter' ? has(self.baseModel) : !has(self.baseModel)",message="baseModel is required for lora-adapter and forbidden for model"
// +kubebuilder:validation:XValidation:rule="self.source == oldSelf.source && self.format == oldSelf.format && self.type == oldSelf.type",message="source, format and type are immutable; create a new Model"
// +kubebuilder:validation:XValidation:rule="has(self.signing) == has(oldSelf.signing) && (!has(self.signing) || self.signing == oldSelf.signing)",message="signing policy is immutable; create a new Model"
// +kubebuilder:validation:XValidation:rule="has(self.baseModel) == has(oldSelf.baseModel) && (!has(self.baseModel) || self.baseModel == oldSelf.baseModel)",message="baseModel is immutable; create a new Model"
// +kubebuilder:validation:XValidation:rule="(has(self.trustRemoteCode) ? self.trustRemoteCode : false) == (has(oldSelf.trustRemoteCode) ? oldSelf.trustRemoteCode : false)",message="trustRemoteCode is immutable; create a new Model"
// +kubebuilder:validation:XValidation:rule="self.task == oldSelf.task && (has(self.license) ? self.license : \"\") == (has(oldSelf.license) ? oldSelf.license : \"\") && (has(self.datasets) ? self.datasets : []) == (has(oldSelf.datasets) ? oldSelf.datasets : [])",message="task and provenance are immutable; create a new Model"
type ModelSpec struct {
	// +optional
	// +kubebuilder:validation:MaxLength=256
	DisplayName string `json:"displayName,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=4096
	Description string `json:"description,omitempty"`
	// +kubebuilder:default=model
	Type ModelType `json:"type,omitempty"`
	// BaseModel is the model an adapter applies to.
	// +optional
	BaseModel *ModelReference `json:"baseModel,omitempty"`
	Source    ModelSource     `json:"source"`
	// +kubebuilder:default=safetensors
	Format ModelFormat `json:"format,omitempty"`
	// +kubebuilder:default=text-generation
	Task ModelTask `json:"task,omitempty"`
	// License is an SPDX identifier or "other".
	// +optional
	// +kubebuilder:validation:MaxLength=128
	License string `json:"license,omitempty"`
	// Datasets records declared training-data provenance; acquisition does not infer it.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	Datasets []string `json:"datasets,omitempty"`
	// TrustRemoteCode asks to allow code shipped with the model. A model with
	// executable files is refused unless a ModelApproval of its digest also
	// sets trustRemoteCode.
	// +optional
	TrustRemoteCode bool `json:"trustRemoteCode,omitempty"`
	// +optional
	Signing *ModelSigning `json:"signing,omitempty"`
}

// ModelPhase is the catalog lifecycle of a Model.
// +kubebuilder:validation:Enum=Pending;Downloading;Scanning;Ready;Rejected;Failed
type ModelPhase string

const (
	ModelPending     ModelPhase = "Pending"
	ModelDownloading ModelPhase = "Downloading"
	ModelScanning    ModelPhase = "Scanning"
	ModelReady       ModelPhase = "Ready"
	ModelRejected    ModelPhase = "Rejected"
	ModelFailed      ModelPhase = "Failed"
)

// Model condition types in addition to Ready and Approved.
const (
	ConditionDownloaded        = "Downloaded"
	ConditionScanned           = "Scanned"
	ConditionSignatureVerified = "SignatureVerified"
)

// ModelScan is the result of scanning all files of a model.
type ModelScan struct {
	// +kubebuilder:validation:Enum=Passed;Failed
	Result string `json:"result"`
	// Scanner is the scanner name and version, e.g. "modelscan 0.8.1".
	Scanner string `json:"scanner"`
	// HasExecutableCode is true when files with code (custom modeling code,
	// pickle) were found.
	// +optional
	HasExecutableCode bool `json:"hasExecutableCode,omitempty"`
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Findings []string `json:"findings,omitempty"`
	// +optional
	ScannedAt *metav1.Time `json:"scannedAt,omitempty"`
}

// ModelStatus is written by the catalog controller.
type ModelStatus struct {
	// +optional
	Phase ModelPhase `json:"phase,omitempty"`
	// Digest is "sha256:<hex>" of the canonical file manifest (sorted paths
	// with per-file sha256). It identifies the weights everywhere: in the
	// bucket path, ModelApproval, endpoint revisions and usage events.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Digest string `json:"digest,omitempty"`
	// StorageURI is the content-addressed location in the model bucket,
	// s3://<bucket>/models/sha256/<hex>/.
	// +optional
	StorageURI string `json:"storageURI,omitempty"`
	// ManifestURI points at the per-file digest manifest that init
	// containers verify before serving.
	// +optional
	ManifestURI string `json:"manifestURI,omitempty"`
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// +optional
	Scan *ModelScan `json:"scan,omitempty"`
	// SignedBy is the verified signer identity.
	// +optional
	SignedBy string `json:"signedBy,omitempty"`
	// AIBOMURI points at the CycloneDX ML-BOM of the model.
	// +optional
	AIBOMURI string `json:"aibomURI,omitempty"`
	// ApprovedBy names the ModelApproval currently admitting Digest.
	// +optional
	ApprovedBy string `json:"approvedBy,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=aimodel
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="Task",type="string",JSONPath=".spec.task"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Digest",type="string",JSONPath=".status.digest",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Model is a customer model or adapter in the tenant's catalog.
type Model struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelSpec   `json:"spec"`
	Status ModelStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ModelList contains a list of Model.
type ModelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Model `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=aiclustermodel
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="Task",type="string",JSONPath=".spec.task"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Digest",type="string",JSONPath=".status.digest",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ClusterModel is a provider model visible to all tenants. It is downloaded
// and served in the provider tenant.
type ClusterModel struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelSpec   `json:"spec"`
	Status ModelStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ClusterModelList contains a list of ClusterModel.
type ClusterModelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterModel `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Model{}, &ModelList{}, &ClusterModel{}, &ClusterModelList{})
}
