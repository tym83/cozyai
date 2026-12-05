// Package training integrates immutable training tasks with Kubeflow Trainer v2.
package training

import (
	"context"
	"encoding/json"
	"fmt"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strconv"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/usage"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var trainGVK = schema.GroupVersionKind{Group: "trainer.kubeflow.org", Version: "v1alpha1", Kind: "TrainJob"}
var runtimeGVK = schema.GroupVersionKind{Group: "trainer.kubeflow.org", Version: "v1alpha1", Kind: "TrainingRuntime"}

const labelJob = "ai.aenix.io/training-job"

func Name(j *api.AITrainingJob) string { return "training-" + string(j.UID) }
func labels(j *api.AITrainingJob) map[string]string {
	return core.Labels(j.Namespace, usage.ProductGPUPod, map[string]string{
		labelJob: j.Name, "ai.aenix.io/training-uid": string(j.UID), api.LabelBillable: "true",
		api.LabelTemplateID: "llama-factory", api.LabelTemplateVersion: "1",
		"ai.aenix.io/gpu-class": j.Spec.Task.GPU.Class, "ai.aenix.io/capacity-class": "interruptible",
	})
}

// Render creates a private namespaced runtime. Kueue exclusively owns TrainJob
// suspend after creation; the controller never force-applies this field.
func Render(j *api.AITrainingJob, ns string, compute core.Compute) (*unstructured.Unstructured, *unstructured.Unstructured, error) {
	task := j.Spec.Task
	scratch := resource.MustParse("20Gi")
	if task.ScratchSize != nil {
		scratch = task.ScratchSize.DeepCopy()
	}
	if task.Nodes < 1 || task.GPU.Count < 1 || task.Image == "" {
		return nil, nil, fmt.Errorf("invalid training dimensions or image")
	}
	env := []corev1.EnvVar{
		{Name: "COZYAI_CHECKPOINT_ENDPOINT", Value: task.Checkpoint.Endpoint},
		{Name: "COZYAI_CHECKPOINT_BUCKET", Value: task.Checkpoint.Bucket},
		{Name: "COZYAI_CHECKPOINT_PREFIX", Value: j.Namespace + "/" + string(j.UID)},
		{Name: "COZYAI_SAVE_STEPS", Value: strconv.Itoa(int(task.Checkpoint.SaveSteps))},
		{Name: "COZYAI_FINETUNING_TYPE", Value: task.Method},
		{Name: "HOME", Value: "/workspace"},
		{Name: "TMPDIR", Value: "/tmp"},
		{Name: "HF_HUB_DISABLE_TELEMETRY", Value: "1"},
		{Name: "HF_HUB_OFFLINE", Value: "1"},
		{Name: "NCCL_DEBUG", Value: "WARN"},
	}
	for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		env = append(env, corev1.EnvVar{Name: key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: task.Checkpoint.Secret}, Key: key}}})
	}
	annotations := map[string]string{}
	if f := task.Fabric; f != nil {
		annotations["kueue.x-k8s.io/podset-required-topology"] = f.TopologyKey
		if f.NetworkAttachment != "" {
			data, err := json.Marshal([]map[string]string{{"name": f.NetworkAttachment, "namespace": ns, "interface": f.Interface}})
			if err != nil {
				return nil, nil, err
			}
			annotations["k8s.v1.cni.cncf.io/networks"] = string(data)
		}
		rn := corev1.ResourceName(f.ResourceName)
		if rn == compute.ResourceName || rn == corev1.ResourceCPU || rn == corev1.ResourceMemory {
			return nil, nil, fmt.Errorf("RDMA resource must be distinct from compute resources")
		}
		compute.Resources.Requests[rn] = resource.MustParse("1")
		compute.Resources.Limits[rn] = resource.MustParse("1")
		env = append(env, corev1.EnvVar{Name: "NCCL_IB_DISABLE", Value: "0"}, corev1.EnvVar{Name: "NCCL_NET", Value: "IB"}, corev1.EnvVar{Name: "NCCL_NET_GDR_LEVEL", Value: "SYS"}, corev1.EnvVar{Name: "NCCL_IB_HCA", Value: "=" + f.HCA}, corev1.EnvVar{Name: "NCCL_SOCKET_IFNAME", Value: "=" + f.Interface}, corev1.EnvVar{Name: "NCCL_IB_GID_INDEX", Value: strconv.Itoa(int(f.GIDIndex))})
	} else {
		env = append(env, corev1.EnvVar{Name: "NCCL_IB_DISABLE", Value: "1"})
	}
	pod := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels(j), Annotations: annotations}, Spec: corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: core.Ptr(false), TerminationGracePeriodSeconds: core.Ptr[int64](120), Tolerations: compute.Tolerations,
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: core.Ptr(true), RunAsUser: core.Ptr[int64](1000), FSGroup: core.Ptr[int64](1000), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers: []corev1.Container{{Name: "node", Image: task.Image, Command: []string{"python", "/opt/cozyai/train.py"}, Env: env, Resources: compute.Resources,
			SecurityContext: &corev1.SecurityContext{ReadOnlyRootFilesystem: core.Ptr(true), AllowPrivilegeEscalation: core.Ptr(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
			VolumeMounts:    []corev1.VolumeMount{{Name: "config", MountPath: "/config", ReadOnly: true}, {Name: "work", MountPath: "/workspace"}, {Name: "tmp", MountPath: "/tmp"}, {Name: "shm", MountPath: "/dev/shm"}}}},
		Volumes: []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: core.Ptr(resource.MustParse("1Gi"))}}}, {Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: task.ConfigMap}}}}, {Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &scratch}}}, {Name: "shm", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: core.Ptr(resource.MustParse("8Gi"))}}}},
	}}
	pm, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&pod)
	if err != nil {
		return nil, nil, err
	}
	rt := core.Object(runtimeGVK, ns, Name(j))
	runtimeLabels := labels(j)
	runtimeLabels["trainer.kubeflow.org/framework"] = "torch"
	rt.SetLabels(runtimeLabels)
	rt.Object["spec"] = map[string]any{
		"mlPolicy": map[string]any{"numNodes": int64(task.Nodes), "torch": map[string]any{}},
		"template": map[string]any{"metadata": map[string]any{"labels": stringMap(labels(j))}, "spec": map[string]any{
			"replicatedJobs": []any{map[string]any{"name": "node", "replicas": int64(1), "template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"trainer.kubeflow.org/trainjob-ancestor-step": "trainer"}},
				"spec":     map[string]any{"parallelism": int64(task.Nodes), "completions": int64(task.Nodes), "completionMode": "Indexed", "backoffLimit": int64(0), "template": pm},
			}}},
			"failurePolicy": map[string]any{"maxRestarts": int64(3)},
		}},
	}
	tj := core.Object(trainGVK, ns, Name(j))
	l := labels(j)
	l[core.LabelKueueQueue] = core.LocalQueueName
	tj.SetLabels(l)
	tj.Object["spec"] = map[string]any{"runtimeRef": map[string]any{"apiGroup": "trainer.kubeflow.org", "kind": "TrainingRuntime", "name": rt.GetName()}, "trainer": map[string]any{"numNodes": int64(task.Nodes), "numProcPerNode": int64(task.GPU.Count)}, "suspend": true}
	return rt, tj, nil
}
func stringMap(in map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ResolveCompute supplies the same resource vector to admission and rendering.
func ResolveCompute(ctx context.Context, reader client.Reader, task api.TrainingTask) (core.Compute, error) {
	compute, err := core.ResolveCompute(ctx, reader, &task.GPU, nil)
	if err != nil {
		return compute, err
	}
	if task.NodeResources != nil {
		if task.NodeResources.CPU.Sign() <= 0 || task.NodeResources.Memory.Sign() <= 0 {
			return compute, fmt.Errorf("node CPU and memory must be positive")
		}
		compute.Resources.Requests[corev1.ResourceCPU] = task.NodeResources.CPU
		compute.Resources.Requests[corev1.ResourceMemory] = task.NodeResources.Memory
	}
	compute.Resources.Limits[corev1.ResourceMemory] = compute.Resources.Requests[corev1.ResourceMemory]
	scratch := resource.MustParse("20Gi")
	if task.ScratchSize != nil {
		scratch = task.ScratchSize.DeepCopy()
	}
	if scratch.Sign() <= 0 {
		return compute, fmt.Errorf("scratchSize must be positive")
	}
	compute.Resources.Requests[corev1.ResourceEphemeralStorage] = scratch
	compute.Resources.Limits[corev1.ResourceEphemeralStorage] = scratch
	return compute, nil
}
