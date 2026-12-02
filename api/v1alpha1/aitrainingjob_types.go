package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TrainingTask is immutable: retries always use the same image and data.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="task is immutable; create a new AITrainingJob"
// +kubebuilder:validation:XValidation:rule="!has(self.nodeResources) || (quantity(string(self.nodeResources.cpu)).isGreaterThan(quantity('0')) && quantity(string(self.nodeResources.memory)).isGreaterThan(quantity('0')))",message="node CPU and memory must be positive"
type TrainingTask struct {
	// NodeResources sizes each trainer, independently of the GPU count.
	// +optional
	NodeResources *CPURequest `json:"nodeResources,omitempty"`
	// ScratchSize bounds local inputs/checkpoints; request matching ephemeral capacity.
	// +optional
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="scratchSize must be positive"
	ScratchSize *resource.Quantity `json:"scratchSize,omitempty"`

	// Image contains the LLaMA-Factory runtime and cozyai checkpoint callback.
	// +kubebuilder:validation:Pattern=`^[^@\s]+@sha256:[0-9a-f]{64}$`
	Image string `json:"image"`
	// ConfigMap names immutable configuration in the workload namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ConfigMap string `json:"configMap"`
	// +kubebuilder:validation:Enum=lora;full
	Method string `json:"method"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=512
	Nodes      int32              `json:"nodes"`
	GPU        GPURequest         `json:"gpu"`
	Checkpoint TrainingCheckpoint `json:"checkpoint"`
	// +optional
	Fabric *TrainingFabric `json:"fabric,omitempty"`
}

// TrainingCheckpoint identifies a private, per-job prefix in an S3-compatible
// store. The runtime appends the AITrainingJob UID to prevent stale restores.
type TrainingCheckpoint struct {
	// +kubebuilder:validation:Pattern=`^https://[^\s]+$`
	Endpoint string `json:"endpoint"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`
	Bucket string `json:"bucket"`
	// Secret has AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY; workload namespace only.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Secret string `json:"secret"`
	// +kubebuilder:default=100
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	SaveSteps int32 `json:"saveSteps,omitempty"`
}

// TrainingFabric requests device-plugin RDMA resources without privileged pods
// or host networking. The cluster administrator configures the NIC plugin.
type TrainingFabric struct {
	// NetworkAttachment optionally selects a Multus NAD in the workload namespace.
	// The fabric interface is requested explicitly; cross-namespace attachments are forbidden.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	NetworkAttachment string `json:"networkAttachment,omitempty"`

	// TopologyKey is the Kueue topology level representing one IB/RoCE block.
	// +kubebuilder:validation:Pattern=`^[a-z0-9.-]+/[A-Za-z0-9_.-]+$`
	// +kubebuilder:validation:MaxLength=253
	TopologyKey string `json:"topologyKey"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9.-]+/[A-Za-z0-9_.-]+$`
	// +kubebuilder:validation:MaxLength=253
	ResourceName string `json:"resourceName"`
	// HCA and interface names are NCCL exact-match selectors, not shell input.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_,:.-]{1,128}$`
	HCA string `json:"hca"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]{1,64}$`
	Interface string `json:"interface"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=255
	GIDIndex int32 `json:"gidIndex"`
}

type AITrainingJobSpec struct {
	Task TrainingTask `json:"task"`
	// Suspended stops execution; resumption restores the last committed checkpoint.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

type AITrainingJobStatus struct {
	// +optional
	// +kubebuilder:validation:Enum=Pending;Queued;Running;Suspended;Complete;Failed
	Phase string `json:"phase,omitempty"`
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
// +kubebuilder:resource:shortName=aitj
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// AITrainingJob runs a tenant training task through Trainer v2 and Kueue.
type AITrainingJob struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AITrainingJobSpec   `json:"spec"`
	Status            AITrainingJobStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type AITrainingJobList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AITrainingJob `json:"items"`
}

func init() { SchemeBuilder.Register(&AITrainingJob{}, &AITrainingJobList{}) }
