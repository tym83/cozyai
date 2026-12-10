// Package inference renders and reconciles approved model revisions.
package inference

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/usage"
)

var (
	digestImage   = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Artifact has already passed catalog and current approval checks.
type Artifact struct {
	Type            api.ModelType
	BaseModel       *api.ModelReference
	Digest          string
	Format          api.ModelFormat
	TrustRemoteCode bool
}
type Adapter struct {
	Name     string
	Artifact Artifact
}

func RevisionName(e *api.InferenceEndpoint, revision string) string {
	sum := sha256.Sum256([]byte(string(e.UID) + "/" + revision))
	return fmt.Sprintf("inference-%x", sum[:12])
}

func syncContainer(name, root string, a Artifact, opts core.Options) corev1.Container {
	c := corev1.Container{Name: name, Image: opts.Images.Downloader, Args: []string{"sync"}, Env: []corev1.EnvVar{
		{Name: "MODEL_DIGEST", Value: a.Digest},
		{Name: "MODEL_FORMAT", Value: string(a.Format)},
		{Name: "MODEL_ROOT", Value: root},
		{Name: "MODEL_BUCKET", Value: opts.ModelBucket},
		{Name: "MODEL_BUCKET_ENDPOINT", Value: opts.ModelBucketEndpoint},
	}, VolumeMounts: []corev1.VolumeMount{{Name: "weights", MountPath: "/models"}, {Name: "work", MountPath: "/work"}}}
	if a.TrustRemoteCode {
		c.Env = append(c.Env, corev1.EnvVar{Name: "APPROVED_CODE_DIGEST", Value: a.Digest})
	}
	if opts.ModelBucketSecret != "" {
		for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
			c.Env = append(c.Env, corev1.EnvVar{Name: "MODEL_BUCKET_" + key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: opts.ModelBucketSecret}, Key: key}}})
		}
	}
	core.ConfigureTelemetry(&c, opts.WorkloadTelemetrySecret)
	return c
}

// RenderRevision gives each revision an independent service and selector. The
// replica count belongs to the controller, including explicit zero replicas.
func RenderRevision(e *api.InferenceEndpoint, revision, namespace string, a Artifact, adapters []Adapter, compute core.Compute, replicas int32, opts core.Options) (*appsv1.Deployment, *corev1.Service, error) {
	if !digestPattern.MatchString(a.Digest) {
		return nil, nil, fmt.Errorf("invalid model digest")
	}
	image := opts.Images.VLLMCPU
	if e.Spec.GPU != nil {
		image = opts.Images.VLLMGPU
	}
	args := []string{"/models/base", "--host", "0.0.0.0", "--port", "8000"}
	probe := "/health"
	switch e.Spec.Backend {
	case "", api.BackendVLLM:
		if a.Format != "" && a.Format != "safetensors" && a.Format != "gguf" {
			return nil, nil, fmt.Errorf("vLLM requires safetensors or GGUF")
		}
		if a.Format == "gguf" {
			args[0] = "/models/base/model.gguf"
			args = append(args, "--tokenizer", "/models/base")
		}
		served := e.Name
		if e.Spec.Publish != nil {
			served = e.Spec.Publish.Name
		}
		args = append(args, "--served-model-name", served, e.Namespace+"/"+e.Name)
		if a.TrustRemoteCode {
			args = append(args, "--trust-remote-code")
		}
		if e.Spec.Engine.TensorParallelSize > 0 {
			args = append(args, "--tensor-parallel-size", strconv.Itoa(int(e.Spec.Engine.TensorParallelSize)))
		}
		if e.Spec.Engine.MaxModelLen > 0 {
			args = append(args, "--max-model-len", strconv.Itoa(int(e.Spec.Engine.MaxModelLen)))
		}
		if e.Spec.Engine.Quantization != "" {
			args = append(args, "--quantization", e.Spec.Engine.Quantization)
		}
	case api.BackendNIM:
		if e.Spec.NIM == nil || e.Spec.GPU == nil || len(adapters) != 0 || a.TrustRemoteCode || a.Format != "safetensors" {
			return nil, nil, fmt.Errorf("NIM requires configuration, GPU and approved safetensors without executable code or adapters")
		}
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(e.Spec.NIM.Profile) || e.Spec.NIM.NGCSecretRef.Name == "" || e.Spec.NIM.NGCSecretRef.Key == "" || e.Spec.NIM.ImagePullSecret == "" {
			return nil, nil, fmt.Errorf("NIM requires a pinned profile and workload Secret references")
		}
		image = e.Spec.NIM.Image
		args = nil
		probe = "/v1/health/ready"
	case api.BackendTriton:
		if a.Format != "onnx" && a.Format != "xgboost" && a.Format != "sklearn" {
			return nil, nil, fmt.Errorf("Triton requires ONNX, XGBoost or exported sklearn weights")
		}
		if len(adapters) > 0 {
			return nil, nil, fmt.Errorf("Triton does not support vLLM LoRA adapters")
		}
		image = opts.Images.Triton
		args = []string{"tritonserver", "--model-repository=/models/base", "--http-port=8000"}
		probe = "/v2/health/ready"
	default:
		return nil, nil, fmt.Errorf("backend %s adapter is not installed in this controller", e.Spec.Backend)
	}
	if !digestImage.MatchString(image) || !digestImage.MatchString(opts.Images.Downloader) {
		return nil, nil, fmt.Errorf("serving and downloader images must be digest-pinned")
	}
	labels := core.Labels(e.Namespace, usage.ProductInferenceEndpoint, map[string]string{api.LabelEndpoint: e.Name, api.LabelRevision: revision, api.LabelBillable: "true"})
	for _, key := range []string{"ai.aenix.io/aisystem", "aep.aenix.io/project"} {
		if value := e.Labels[key]; value != "" {
			labels[key] = value
		}
	}
	if e.Spec.GPU != nil {
		labels["ai.aenix.io/gpu-class"] = e.Spec.GPU.Class
	}
	labels["ai.aenix.io/capacity-class"] = string(e.Spec.CapacityClass)
	selector := map[string]string{"ai.aenix.io/revision-id": RevisionName(e, revision)}
	labels["ai.aenix.io/revision-id"] = RevisionName(e, revision)
	init := []corev1.Container{syncContainer("weights", "/models/base", a, opts)}
	if len(adapters) > 0 {
		args = append(args, "--enable-lora", "--lora-modules")
	}
	for i, adapter := range adapters {
		if !digestPattern.MatchString(adapter.Artifact.Digest) {
			return nil, nil, fmt.Errorf("invalid adapter digest")
		}
		root := fmt.Sprintf("/models/adapter-%d", i)
		init = append(init, syncContainer(fmt.Sprintf("adapter-%d", i), root, adapter.Artifact, opts))
		args = append(args, adapter.Name+"="+root)
	}
	engine := corev1.Container{Name: "engine", Image: image, Command: []string{"vllm", "serve"}, Args: args, Resources: compute.Resources, Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8000}}, VolumeMounts: []corev1.VolumeMount{{Name: "weights", MountPath: "/models", ReadOnly: true}, {Name: "work", MountPath: "/tmp"}}, Env: []corev1.EnvVar{{Name: "HF_HUB_OFFLINE", Value: "1"}, {Name: "HF_HUB_DISABLE_TELEMETRY", Value: "1"}, {Name: "VLLM_NO_USAGE_STATS", Value: "1"}}, ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: probe, Port: intstr.FromInt32(8000)}}}}
	if e.Spec.GPU == nil && e.Spec.Backend != api.BackendTriton {
		// The CPU runtime's auto affinity sees host cores, not the cgroup CPU
		// quota. Honor the container budget instead of spawning host-sized pools.
		if opts.VLLMCPUKVCacheGiB > 0 {
			engine.Env = append(engine.Env, corev1.EnvVar{Name: "VLLM_CPU_KVCACHE_SPACE", Value: strconv.FormatUint(uint64(opts.VLLMCPUKVCacheGiB), 10)})
		}
		threads := max(int64(1), compute.Resources.Limits.Cpu().MilliValue()/1000)
		engine.Env = append(engine.Env,
			corev1.EnvVar{Name: "VLLM_CPU_OMP_THREADS_BIND", Value: "nobind"},
			corev1.EnvVar{Name: "OMP_NUM_THREADS", Value: strconv.FormatInt(threads, 10)})
	}
	if e.Spec.Backend == api.BackendTriton {
		engine.Command = []string{"tritonserver"}
		engine.Args = args[1:]
	}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: RevisionName(e, revision), Namespace: namespace, Labels: labels}, Spec: appsv1.DeploymentSpec{Replicas: new(replicas), Selector: &metav1.LabelSelector{MatchLabels: selector}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{SecurityContext: &corev1.PodSecurityContext{FSGroup: new(int64(65532)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}, AutomountServiceAccountToken: new(false), Tolerations: compute.Tolerations, InitContainers: init, Containers: []corev1.Container{engine}, Volumes: []corev1.Volume{{Name: "weights", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}, {Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}}}}}
	sharedMemory := resource.MustParse("1Gi")
	d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes, corev1.Volume{Name: "shm", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &sharedMemory}}})
	d.Spec.Template.Spec.Containers[0].VolumeMounts = append(d.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "shm", MountPath: "/dev/shm"})
	security := &corev1.SecurityContext{ReadOnlyRootFilesystem: new(true), RunAsNonRoot: new(true), RunAsUser: new(int64(65532)), AllowPrivilegeEscalation: new(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{dropAllCapabilities}}}
	for i := range d.Spec.Template.Spec.InitContainers {
		d.Spec.Template.Spec.InitContainers[i].SecurityContext = security.DeepCopy()
	}
	d.Spec.Template.Spec.Containers[0].SecurityContext = security.DeepCopy()
	d.Spec.Template.Spec.Containers[0].Env = append(d.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "HOME", Value: "/tmp"}, corev1.EnvVar{Name: "HF_HOME", Value: "/tmp/hf"})
	if e.Spec.Backend == api.BackendNIM {
		configureNIM(e, d)
	}
	svc := &corev1.Service{ObjectMeta: d.ObjectMeta, Spec: corev1.ServiceSpec{Selector: selector, Ports: []corev1.ServicePort{{Name: "http", Port: 8000, TargetPort: intstr.FromInt32(8000)}}}}
	if opts.ServiceMonitors {
		svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{Name: metricsPortName, Port: 8085, TargetPort: intstr.FromInt32(8085)})
		if e.Namespace == opts.ProviderNamespace {
			if !digestImage.MatchString(opts.Images.BackendProxy) {
				return nil, nil, fmt.Errorf("metrics proxy image must be digest-pinned")
			}
			proxy := metricsContainer(e, opts.Images.BackendProxy)
			core.ConfigureTelemetry(&proxy, opts.WorkloadTelemetrySecret)
			d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, proxy)
		}
	}
	return d, svc, nil
}

// NetworkPolicy denies all egress and admits only gateway pods in the platform
// namespace. Remote gateway connectivity requires an explicitly configured relay.
func NetworkPolicy(e *api.InferenceEndpoint, namespace string, opts core.Options) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "inference-" + string(e.UID), Namespace: namespace, Labels: core.Labels(e.Namespace, usage.ProductInferenceEndpoint, map[string]string{api.LabelEndpoint: e.Name})}, Spec: networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{api.LabelEndpoint: e.Name}}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": opts.ControllerNamespace}}, PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "cozyai-gateway"}}}}, Ports: []networkingv1.NetworkPolicyPort{{Port: core.Ptr(intstr.FromInt32(8000))}}}},
	}}
}
