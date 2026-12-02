package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// InferenceBackend is the serving runtime of an endpoint.
// +kubebuilder:validation:Enum=vllm;triton;dynamo;kserve;nim
type InferenceBackend string

const (
	BackendNIM    InferenceBackend = "nim"
	BackendVLLM   InferenceBackend = "vllm"
	BackendTriton InferenceBackend = "triton"
	BackendDynamo InferenceBackend = "dynamo"
	BackendKServe InferenceBackend = "kserve"
)

// EndpointRevision is one model digest behind the endpoint with a traffic
// weight. Rollback is a weight change; a revision with weight 0 and mirror
// true receives shadow traffic whose responses are discarded.
// +kubebuilder:validation:XValidation:rule="!has(self.mirror) || !self.mirror || self.weight == 0",message="a mirror revision must have weight 0"
type EndpointRevision struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`
	Name  string         `json:"name"`
	Model ModelReference `json:"model"`
	// Digest pins the model digest. When empty the controller resolves it
	// from the model status once and records it in status; it never follows
	// a changed digest silently.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Digest string `json:"digest,omitempty"`
	// Weight is the share of traffic in percent.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	Weight int32 `json:"weight"`
	// Mirror sends a copy of traffic to a zero-weight revision.
	// +optional
	Mirror bool `json:"mirror,omitempty"`
}

// LoRAAdapter serves an adapter on the endpoint's base model under its own
// gateway name.
type LoRAAdapter struct {
	// Name is the model name clients use in requests.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`
	Name  string         `json:"name"`
	Model ModelReference `json:"model"`
}

// EngineOptions are runtime options of the serving engine.
type EngineOptions struct {
	// +optional
	// +kubebuilder:validation:Enum=1;2;4;8
	TensorParallelSize int32 `json:"tensorParallelSize,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=awq;gptq;fp8
	Quantization string `json:"quantization,omitempty"`
	// MaxModelLen is the context length in tokens.
	// +optional
	// +kubebuilder:validation:Minimum=256
	MaxModelLen int32 `json:"maxModelLen,omitempty"`
}

// Scaling bounds the replicas of an endpoint. Only the controller changes
// the replica count (DESIGN §3.6).
// +kubebuilder:validation:XValidation:rule="self.minReplicas <= self.maxReplicas",message="minReplicas must not exceed maxReplicas"
type Scaling struct {
	// MinReplicas 0 allows scale to zero.
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	MinReplicas int32 `json:"minReplicas"`
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	MaxReplicas int32 `json:"maxReplicas"`
	// IdleTimeout is the time without requests before scaling to
	// minReplicas when it is 0.
	// +kubebuilder:default="10m"
	IdleTimeout metav1.Duration `json:"idleTimeout,omitempty"`
	// TargetInFlight is the in-flight requests per replica the scaler aims
	// for when scaling up.
	// +optional
	// +kubebuilder:validation:Minimum=1
	TargetInFlight int32 `json:"targetInFlight,omitempty"`
}

// Visibility is who may call a published endpoint through the gateway.
// +kubebuilder:validation:Enum=tenant;public
type Visibility string

const (
	// VisibilityTenant allows keys of the owning tenant only.
	VisibilityTenant Visibility = "tenant"
	// VisibilityPublic allows all tenants; only the provider tenant may use it.
	VisibilityPublic Visibility = "public"
)

// Publish exposes the endpoint through the gateway.
type Publish struct {
	// Name is the model name in requests and /v1/models. Names are unique
	// per tenant; public names are unique globally.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`
	Name string `json:"name"`
	// +kubebuilder:default=tenant
	Visibility Visibility `json:"visibility,omitempty"`
}

// InferenceEndpointSpec is owned by Flux through the application chart.
// +kubebuilder:validation:XValidation:rule="has(self.gpu) != has(self.cpu)",message="exactly one of gpu or cpu must be set"
// +kubebuilder:validation:XValidation:rule="self.revisions.map(r, r.weight).sum() == 100",message="revision weights must sum to 100"
// +kubebuilder:validation:XValidation:rule="(self.backend == 'nim') == has(self.nim)",message="nim configuration is required only for backend nim"
// +kubebuilder:validation:XValidation:rule="self.backend != 'nim' || (has(self.gpu) && (!has(self.loraAdapters) || size(self.loraAdapters) == 0))",message="NIM requires GPU and does not accept vLLM adapters"
type InferenceEndpointSpec struct {
	// +optional
	NIM *NIMOptions `json:"nim,omitempty"`

	// +kubebuilder:default=vllm
	Backend InferenceBackend `json:"backend,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=name
	Revisions []EndpointRevision `json:"revisions"`
	// GPU and CPU are mutually exclusive; exactly one is set.
	// +optional
	GPU *GPURequest `json:"gpu,omitempty"`
	// +optional
	CPU *CPURequest `json:"cpu,omitempty"`
	// +optional
	Engine EngineOptions `json:"engine,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=name
	LoRAAdapters []LoRAAdapter `json:"loraAdapters,omitempty"`
	// +kubebuilder:default={minReplicas: 0, maxReplicas: 1, idleTimeout: "10m"}
	Scaling Scaling `json:"scaling,omitempty"`
	// +optional
	Publish *Publish `json:"publish,omitempty"`
	// +kubebuilder:default=on-demand
	CapacityClass CapacityClass `json:"capacityClass,omitempty"`
	// Suspended is the user's switch: 0 replicas, requests are refused with
	// reason Suspended. Suspension by a UsagePolicy is not this field.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// EndpointState is the endpoint state machine of DESIGN §4.3:
// Pending → Loading → Ready ↔ Scaling → Idle (0 replicas) → Activating → Ready;
// Failed with a reason.
// +kubebuilder:validation:Enum=Pending;Loading;Ready;Scaling;Idle;Activating;Failed
type EndpointState string

const (
	EndpointPending    EndpointState = "Pending"
	EndpointLoading    EndpointState = "Loading"
	EndpointReady      EndpointState = "Ready"
	EndpointScaling    EndpointState = "Scaling"
	EndpointIdle       EndpointState = "Idle"
	EndpointActivating EndpointState = "Activating"
	EndpointFailed     EndpointState = "Failed"
)

// EndpointFailureReason explains state Failed. The gateway maps each
// reason to a distinct error for clients.
// +kubebuilder:validation:Enum=NoCapacity;QuotaExceeded;ImagePull;ModelLoad;Unapproved
type EndpointFailureReason string

const (
	ReasonNoCapacity    EndpointFailureReason = "NoCapacity"
	ReasonQuotaExceeded EndpointFailureReason = "QuotaExceeded"
	ReasonImagePull     EndpointFailureReason = "ImagePull"
	ReasonModelLoad     EndpointFailureReason = "ModelLoad"
	ReasonUnapproved    EndpointFailureReason = "Unapproved"
)

// RevisionStatus is the resolved state of one revision.
type RevisionStatus struct {
	// ServiceURL is the address of this revision reachable by the gateway.
	// Required for endpoints with multiple revisions, including mirrors.
	// +optional
	ServiceURL string `json:"serviceURL,omitempty"`
	Name       string `json:"name"`
	// +optional
	Digest string `json:"digest,omitempty"`
	// +optional
	Weight int32 `json:"weight,omitempty"`
	// +optional
	Replicas int32 `json:"replicas,omitempty"`
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
	// Mirror is true for a shadow revision.
	// +optional
	Mirror bool `json:"mirror,omitempty"`
}

// InferenceEndpointStatus is written by the controller.
type InferenceEndpointStatus struct {
	// +optional
	State EndpointState `json:"state,omitempty"`
	// Reason is set when State is Failed.
	// +optional
	Reason EndpointFailureReason `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	Replicas int32 `json:"replicas,omitempty"`
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	Revisions []RevisionStatus `json:"revisions,omitempty"`
	// +optional
	Workload WorkloadRef `json:"workload,omitempty"`
	// ServiceURL is the in-cluster URL the gateway routes to, reachable from
	// the management cluster.
	// +optional
	ServiceURL string `json:"serviceURL,omitempty"`
	// PublishedName is the gateway model name in effect.
	// +optional
	PublishedName string `json:"publishedName,omitempty"`
	// +optional
	LastActivationTime *metav1.Time `json:"lastActivationTime,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions: Ready, Approved, Published, Suspended.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=aiep
// +kubebuilder:printcolumn:name="Backend",type="string",JSONPath=".spec.backend"
// +kubebuilder:printcolumn:name="Model",type="string",JSONPath=".status.publishedName"
// +kubebuilder:printcolumn:name="State",type="string",JSONPath=".status.state"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.reason"
// +kubebuilder:printcolumn:name="Ready",type="integer",JSONPath=".status.readyReplicas"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// InferenceEndpoint serves a model from the catalog in the tenant's
// workload cluster and publishes it in the gateway.
type InferenceEndpoint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   InferenceEndpointSpec   `json:"spec"`
	Status InferenceEndpointStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// InferenceEndpointList contains a list of InferenceEndpoint.
type InferenceEndpointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []InferenceEndpoint `json:"items"`
}

func init() {
	SchemeBuilder.Register(&InferenceEndpoint{}, &InferenceEndpointList{})
}

// NIMOptions selects a licensed NVIDIA runtime. Credentials must exist in the
// workload namespace; the controller never copies tenant credentials across clusters.
type NIMOptions struct {
	// Image must be an approved mirror or NGC image pinned by digest.
	// +kubebuilder:validation:Pattern=`^[^@\s]+@sha256:[0-9a-f]{64}$`
	Image string `json:"image"`
	// Profile pins the runtime profile; automatic profile selection is forbidden.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Profile      string       `json:"profile"`
	NGCSecretRef SecretKeyRef `json:"ngcSecretRef"`
	// ImagePullSecret names a kubernetes.io/dockerconfigjson Secret in the workload namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ImagePullSecret string `json:"imagePullSecret"`
}
