package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WorkerScaling bounds the workers of a serverless endpoint. The scaler
// sizes workers from queue depth and jobs in progress and removes only idle
// workers (no active lease) when scaling down.
// +kubebuilder:validation:XValidation:rule="self.minWorkers <= self.maxWorkers",message="minWorkers must not exceed maxWorkers"
type WorkerScaling struct {
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	MinWorkers int32 `json:"minWorkers"`
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=256
	MaxWorkers int32 `json:"maxWorkers"`
	// IdleTimeout is how long an idle worker is kept (and billed) before
	// it is removed.
	// +kubebuilder:default="5s"
	IdleTimeout metav1.Duration `json:"idleTimeout,omitempty"`
	// JobsPerWorker is the queue depth one worker is expected to absorb;
	// desired = ceil((inQueue + inProgress) / jobsPerWorker).
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	JobsPerWorker int32 `json:"jobsPerWorker,omitempty"`
}

// ServerlessEndpointSpec describes a RunPod-compatible queue endpoint.
// +kubebuilder:validation:XValidation:rule="has(self.gpu) != has(self.cpu)",message="exactly one of gpu or cpu must be set"
type ServerlessEndpointSpec struct {
	// Image is the handler image, preferably pinned by digest.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Image string `json:"image"`
	// +optional
	ImagePullSecretName string `json:"imagePullSecretName,omitempty"`
	// +optional
	GPU *GPURequest `json:"gpu,omitempty"`
	// +optional
	CPU *CPURequest `json:"cpu,omitempty"`
	// +kubebuilder:default={minWorkers: 0, maxWorkers: 1, idleTimeout: "5s", jobsPerWorker: 1}
	Scaling WorkerScaling `json:"scaling,omitempty"`
	// ExecutionTimeout fails a job IN_PROGRESS longer than this with
	// TIMED_OUT.
	// +kubebuilder:default="10m"
	ExecutionTimeout metav1.Duration `json:"executionTimeout,omitempty"`
	// ResultTTL is how long results stay retrievable after completion.
	// +kubebuilder:default="30m"
	ResultTTL metav1.Duration `json:"resultTTL,omitempty"`
	// MaxAttempts is how many leases a job may take before FAILED.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	MaxAttempts int32 `json:"maxAttempts,omitempty"`
	// +optional
	NetworkVolume *VolumeMount `json:"networkVolume,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=128
	// +listType=map
	// +listMapKey=name
	Env []EnvVar `json:"env,omitempty"`
	// +kubebuilder:default=on-demand
	CapacityClass CapacityClass `json:"capacityClass,omitempty"`
	// Suspended refuses new /run calls, keeps the queue and stops workers
	// after their current job.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// ServerlessState is the state of a serverless endpoint.
// +kubebuilder:validation:Enum=Pending;Ready;Scaling;Idle;Failed
type ServerlessState string

const (
	ServerlessPending ServerlessState = "Pending"
	ServerlessReady   ServerlessState = "Ready"
	ServerlessScaling ServerlessState = "Scaling"
	ServerlessIdle    ServerlessState = "Idle"
	ServerlessFailed  ServerlessState = "Failed"
)

// ServerlessEndpointStatus is written by the controller; queue figures are
// informational snapshots from the serverless API.
type ServerlessEndpointStatus struct {
	// EndpointID is the id in /v2/<id>/... URLs: stable, opaque, unique
	// across tenants, assigned once by the controller.
	// +optional
	EndpointID string `json:"endpointID,omitempty"`
	// +optional
	State ServerlessState `json:"state,omitempty"`
	// +optional
	Reason EndpointFailureReason `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	Workers int32 `json:"workers,omitempty"`
	// +optional
	BusyWorkers int32 `json:"busyWorkers,omitempty"`
	// +optional
	InQueue int64 `json:"inQueue,omitempty"`
	// +optional
	InProgress int64 `json:"inProgress,omitempty"`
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
// +kubebuilder:resource:shortName=aisls
// +kubebuilder:printcolumn:name="ID",type="string",JSONPath=".status.endpointID"
// +kubebuilder:printcolumn:name="State",type="string",JSONPath=".status.state"
// +kubebuilder:printcolumn:name="Workers",type="integer",JSONPath=".status.workers"
// +kubebuilder:printcolumn:name="Queue",type="integer",JSONPath=".status.inQueue"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ServerlessEndpoint runs handler workers that pull jobs from the platform
// queue through the RunPod worker protocol.
type ServerlessEndpoint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ServerlessEndpointSpec   `json:"spec"`
	Status ServerlessEndpointStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ServerlessEndpointList contains a list of ServerlessEndpoint.
type ServerlessEndpointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ServerlessEndpoint `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ServerlessEndpoint{}, &ServerlessEndpointList{})
}
