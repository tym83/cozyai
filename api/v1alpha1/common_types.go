package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
)

// Well-known labels, annotations and finalizers of the platform.
const (
	// LabelManaged marks namespaces and objects in workload clusters that the
	// platform manages. Kueue only manages namespaces with this label.
	LabelManaged = "ai.aenix.io/managed"
	// LabelEndpoint carries the name of the InferenceEndpoint or
	// ServerlessEndpoint a workload pod belongs to. Network policies admit
	// gateway traffic by this label.
	LabelEndpoint = "ai.aenix.io/endpoint"
	// LabelRevision carries the InferenceEndpoint revision name of a pod.
	LabelRevision = "ai.aenix.io/revision"
	// LabelProduct is the metering product of a pod (see usage.Product).
	LabelProduct = "ai.aenix.io/product"
	// LabelTenant is the tenant namespace on the management cluster that a
	// workload object belongs to.
	LabelTenant = "ai.aenix.io/tenant"
	// LabelBillable marks pods the meter agent captures intervals for.
	LabelBillable = "ai.aenix.io/billable"
	// LabelTemplateID and LabelTemplateVersion identify the GPUPod template
	// a pod was created from; they are copied into every usage interval.
	LabelTemplateID      = "ai.aenix.io/template-id"
	LabelTemplateVersion = "ai.aenix.io/template-version"
	// LabelDeprecated=true on a GPUPodTemplate hides it from new pods.
	LabelDeprecated = "ai.aenix.io/deprecated"

	// AnnotationUsageSuspended is set by the meter on objects suspended by a
	// UsagePolicy, with the policy state as value (Blocked or Suspended). It
	// is never set by users; spec.suspended is the user's switch.
	AnnotationUsageSuspended = "ai.aenix.io/usage-suspended"

	// FinalizerMeter is put on billable pods by the meter agent and removed
	// only after the interval end has been recorded (DESIGN §9.2).
	FinalizerMeter = "ai.aenix.io/meter"

	// FinalizerWorkload is put by the controller on objects that own
	// derived objects in a workload cluster; owner references cannot cross
	// clusters, so the controller deletes them before releasing the object.
	FinalizerWorkload = "ai.aenix.io/workload"

	// LabelSandboxPool carries the SandboxPool name on sandbox pods.
	LabelSandboxPool = "ai.aenix.io/sandbox-pool"
	// LabelGPUPod carries the GPUPod name on its pod and services.
	LabelGPUPod = "ai.aenix.io/gpupod"
	// LabelActivation marks gateway activation Leases (docs/contracts.md §7).
	LabelActivation = "ai.aenix.io/activation"
	// AnnotationEndpoint on an activation Lease is "<namespace>/<name>" of
	// the InferenceEndpoint to wake.
	AnnotationEndpoint = "ai.aenix.io/endpoint"

	// FieldManagerController is the server-side apply field manager of the
	// platform controller in workload clusters.
	FieldManagerController = "cozyai-controller"
	// FieldManagerMeter is the field manager of the meter for status and
	// annotations it writes.
	FieldManagerMeter = "cozyai-meter"
)

// Common condition types.
const (
	ConditionReady     = "Ready"
	ConditionApproved  = "Approved"
	ConditionPublished = "Published"
	ConditionSuspended = "Suspended"
)

// Reasons for the Suspended condition.
const (
	ReasonUserRequested = "UserRequested"
	ReasonUsagePolicy   = "UsagePolicy"
)

// CapacityClass is the commercial class of capacity a workload runs on.
// Interruptible workloads go through Kueue and can be preempted with SIGTERM
// and a 30 second grace period.
// +kubebuilder:validation:Enum=on-demand;interruptible
type CapacityClass string

const (
	CapacityOnDemand      CapacityClass = "on-demand"
	CapacityInterruptible CapacityClass = "interruptible"
)

// GPURequest asks for GPUs of one class. Multi-GPU requests are placed on a
// single node.
type GPURequest struct {
	// Class is the name of a GPUClass.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Class string `json:"class"`
	// Count is the number of GPUs.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Enum=1;2;4;8
	Count int32 `json:"count,omitempty"`
}

// CPURequest runs a workload without GPUs.
type CPURequest struct {
	// +kubebuilder:default="2"
	CPU resource.Quantity `json:"cpu,omitempty"`
	// +kubebuilder:default="8Gi"
	Memory resource.Quantity `json:"memory,omitempty"`
}

// ModelReference points at a Model in the same namespace or at a ClusterModel.
type ModelReference struct {
	// +kubebuilder:default=Model
	// +kubebuilder:validation:Enum=Model;ClusterModel
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// SecretKeyRef selects a key of a Secret in the object's namespace.
type SecretKeyRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// EnvVar is an environment variable with a literal value or a Secret key.
// +kubebuilder:validation:XValidation:rule="has(self.value) != has(self.secretKeyRef)",message="exactly one of value or secretKeyRef must be set"
type EnvVar struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`
	// +optional
	// +kubebuilder:validation:MaxLength=32768
	Value *string `json:"value,omitempty"`
	// +optional
	SecretKeyRef *SecretKeyRef `json:"secretKeyRef,omitempty"`
}

// VolumeMount attaches a NetworkVolume of the same namespace.
type VolumeMount struct {
	// Name of the NetworkVolume.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// +kubebuilder:default="/workspace"
	// +kubebuilder:validation:Pattern=`^/.*`
	MountPath string `json:"mountPath,omitempty"`
}

// Amount is a non-negative decimal money amount in the currency of the
// enclosing object, with up to 9 fractional digits, for example "12.50".
// Money is never a float.
// +kubebuilder:validation:Pattern=`^[0-9]{1,15}(\.[0-9]{1,9})?$`
type Amount string

// Price is a non-negative decimal unit price with up to 12 fractional
// digits, for example "0.000694444444" per GPU-second.
// +kubebuilder:validation:Pattern=`^[0-9]{1,12}(\.[0-9]{1,12})?$`
type Price string

// WorkloadRef is where the controller placed an object in a workload cluster.
type WorkloadRef struct {
	// Cluster is the workload cluster name (ComputePlane or AEP app cluster).
	// +optional
	Cluster string `json:"cluster,omitempty"`
	// Namespace in the workload cluster.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}
