package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TemplateRef selects a GPUPodTemplate by spec.id and spec.version.
type TemplateRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ID string `json:"id"`
	// Version is pinned; empty means the latest at creation, recorded in
	// status and never changed afterwards.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Version string `json:"version,omitempty"`
}

// PodPort exposes a container port.
type PodPort struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// HTTP ports get https://<pod>-<port>.<proxy domain>; TCP ports go
	// through the provider load balancer.
	// +kubebuilder:default=http
	// +kubebuilder:validation:Enum=http;tcp
	Protocol string `json:"protocol,omitempty"`
}

// GPUPodSpec describes an interactive pod in the tenant's ComputePlane.
// +kubebuilder:validation:XValidation:rule="has(self.gpu) != has(self.cpu)",message="exactly one of gpu or cpu must be set"
// +kubebuilder:validation:XValidation:rule="has(self.template) != has(self.image)",message="exactly one of template or image must be set"
type GPUPodSpec struct {
	// +optional
	Template *TemplateRef `json:"template,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Image string `json:"image,omitempty"`
	// +optional
	ImagePullSecretName string `json:"imagePullSecretName,omitempty"`
	// +optional
	GPU *GPURequest `json:"gpu,omitempty"`
	// +optional
	CPU *CPURequest `json:"cpu,omitempty"`
	// ContainerDisk is ephemeral and lost on stop.
	// +kubebuilder:default="20Gi"
	ContainerDisk resource.Quantity `json:"containerDisk,omitempty"`
	// +optional
	NetworkVolume *VolumeMount `json:"networkVolume,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=port
	Ports []PodPort `json:"ports,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	SSHPublicKeys []string `json:"sshPublicKeys,omitempty"`
	// +optional
	// +listType=atomic
	Command []string `json:"command,omitempty"`
	// +optional
	// +listType=atomic
	Args []string `json:"args,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=128
	// +listType=map
	// +listMapKey=name
	Env []EnvVar `json:"env,omitempty"`
	// +kubebuilder:default=on-demand
	CapacityClass CapacityClass `json:"capacityClass,omitempty"`
	// Suspended stops the pod: the pod is deleted, the network volume is
	// kept, the container disk is lost, GPU billing stops.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// GPUPodPhase is the lifecycle of a GPUPod.
// +kubebuilder:validation:Enum=Pending;Starting;Running;Stopping;Stopped;Failed
type GPUPodPhase string

const (
	GPUPodPending  GPUPodPhase = "Pending"
	GPUPodStarting GPUPodPhase = "Starting"
	GPUPodRunning  GPUPodPhase = "Running"
	GPUPodStopping GPUPodPhase = "Stopping"
	GPUPodStopped  GPUPodPhase = "Stopped"
	GPUPodFailed   GPUPodPhase = "Failed"
)

// PortEndpoint is where a port is reachable.
type PortEndpoint struct {
	Port int32 `json:"port"`
	// URL is https://... for HTTP ports or host:port for TCP ports.
	URL string `json:"url"`
}

// GPUPodStatus is written by the controller.
type GPUPodStatus struct {
	// +optional
	Phase GPUPodPhase `json:"phase,omitempty"`
	// +optional
	Reason EndpointFailureReason `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// Template is the resolved template id and version.
	// +optional
	Template *TemplateRef `json:"template,omitempty"`
	// +optional
	Workload WorkloadRef `json:"workload,omitempty"`
	// PodName in the workload cluster.
	// +optional
	PodName string `json:"podName,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=port
	Endpoints []PortEndpoint `json:"endpoints,omitempty"`
	// SSH is the ssh destination, "<pod>@ssh.<domain>".
	// +optional
	SSH string `json:"ssh,omitempty"`
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=aipod
// +kubebuilder:printcolumn:name="GPU",type="string",JSONPath=".spec.gpu.class"
// +kubebuilder:printcolumn:name="Count",type="integer",JSONPath=".spec.gpu.count"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// GPUPod is an interactive pod with GPUs in the tenant's ComputePlane.
type GPUPod struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GPUPodSpec   `json:"spec"`
	Status GPUPodStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// GPUPodList contains a list of GPUPod.
type GPUPodList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUPod `json:"items"`
}

func init() {
	SchemeBuilder.Register(&GPUPod{}, &GPUPodList{})
}
