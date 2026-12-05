package inference

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
)

func TestRevisionRendering(t *testing.T) {
	pin := "@sha256:" + strings.Repeat("a", 64)
	opts := core.Options{Images: core.Images{Downloader: "download" + pin, VLLMGPU: "gpu" + pin, VLLMCPU: "cpu" + pin, Triton: "triton" + pin}, ModelBucketSecret: "bucket", ControllerNamespace: "cozy-ai"}
	for _, tc := range []struct {
		name    string
		backend api.InferenceBackend
		gpu     bool
		image   string
	}{{"cpu", api.BackendVLLM, false, "cpu"}, {"gpu", api.BackendVLLM, true, "gpu"}, {"triton", api.BackendTriton, false, "triton"}} {
		t.Run(tc.name, func(t *testing.T) {
			e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "endpoint", Namespace: "tenant-a", UID: types.UID("abc"), Labels: map[string]string{api.LabelAISystem: "credit", "aep.aenix.io/project": "bank", "unrelated": "private"}}, Spec: api.InferenceEndpointSpec{Backend: tc.backend}}
			if tc.gpu {
				e.Spec.GPU = &api.GPURequest{Class: "gpu", Count: 1}
			}
			a := Artifact{Digest: "sha256:" + strings.Repeat("b", 64), Format: "safetensors"}
			if tc.backend == api.BackendTriton {
				a.Format = "onnx"
			}
			d, svc, err := RenderRevision(e, "blue", "tenant-a", a, nil, core.Compute{}, 0, opts)
			if err != nil {
				t.Fatal(err)
			}
			if d.Spec.Template.Labels[api.LabelAISystem] != "credit" || d.Spec.Template.Labels["aep.aenix.io/project"] != "bank" || d.Spec.Template.Labels["unrelated"] != "" {
				t.Fatal("allocation labels were not propagated selectively")
			}
			if *d.Spec.Replicas != 0 || d.Spec.Template.Spec.Containers[0].Image != tc.image+pin {
				t.Fatal("wrong runtime or replica count")
			}
			if tc.backend != api.BackendTriton && (strings.Join(d.Spec.Template.Spec.Containers[0].Command, " ") != "vllm serve" || d.Spec.Template.Spec.Containers[0].Args[0] != "/models/base") {
				t.Fatal("runtime command does not match pinned vLLM CLI")
			}
			if tc.gpu || tc.backend == api.BackendTriton {
				for _, env := range d.Spec.Template.Spec.Containers[0].Env {
					if env.Name == "OMP_NUM_THREADS" || env.Name == "VLLM_CPU_OMP_THREADS_BIND" {
						t.Fatal("CPU vLLM thread policy applied to another runtime")
					}
				}
			}
			if *d.Spec.Template.Spec.AutomountServiceAccountToken {
				t.Fatal("API token mounted")
			}
			if len(d.Spec.Template.Spec.InitContainers) != 1 || d.Spec.Template.Spec.InitContainers[0].Args[0] != "sync" {
				t.Fatal("verification init missing")
			}
			if len(d.Spec.Template.Spec.Containers[0].EnvFrom) != 0 {
				t.Fatal("bucket credentials leaked into engine")
			}
			if svc.Spec.Selector["ai.aenix.io/revision-id"] != d.Name {
				t.Fatal("selector mismatch")
			}
			other, _, err := RenderRevision(e, "green", "tenant-a", a, nil, core.Compute{}, 1, opts)
			if err != nil {
				t.Fatal(err)
			}
			if d.Name == other.Name {
				t.Fatal("revisions collide")
			}
			policy := NetworkPolicy(e, "tenant-a", opts)
			if len(policy.Spec.Egress) != 0 || len(policy.Spec.PolicyTypes) != 2 {
				t.Fatal("policy is not deny by default")
			}
			peer := policy.Spec.Ingress[0].From[0]
			if peer.NamespaceSelector == nil || peer.PodSelector == nil {
				t.Fatal("gateway peer is not constrained")
			}
		})
	}
}

func TestLoRAAndRemoteCode(t *testing.T) {
	pin := "image@sha256:" + strings.Repeat("a", 64)
	opts := core.Options{Images: core.Images{Downloader: pin, VLLMCPU: pin}}
	e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{UID: "abc"}}
	a := Artifact{Digest: "sha256:" + strings.Repeat("b", 64), Format: "safetensors"}
	d, _, err := RenderRevision(e, "r", "tenant", a, []Adapter{{Name: "adapter", Artifact: a}}, core.Compute{}, 1, opts)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(d.Spec.Template.Spec.Containers[0].Args, " ")
	if !strings.Contains(args, "adapter=/models/adapter-0") || strings.Contains(args, "--trust-remote-code") {
		t.Fatal(args)
	}
	a.TrustRemoteCode = true
	d, _, err = RenderRevision(e, "r", "tenant", a, nil, core.Compute{}, 1, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(d.Spec.Template.Spec.Containers[0].Args, " "), "--trust-remote-code") {
		t.Fatal("approved remote code missing")
	}
	e.Spec.Backend = api.BackendKServe
	if _, _, err = RenderRevision(e, "r", "tenant", a, nil, core.Compute{}, 1, opts); err == nil {
		t.Fatal("uninstalled backend accepted")
	}
}

func TestAdapterBaseBinding(t *testing.T) {
	base := api.ModelReference{Name: "base"}
	revisions := []api.EndpointRevision{{Name: "r", Model: base}}
	for _, tc := range []struct {
		name     string
		artifact Artifact
		valid    bool
	}{
		{"valid", Artifact{Type: api.ModelTypeLoRAAdapter, Format: "safetensors", BaseModel: &base}, true},
		{"ordinary model", Artifact{Type: api.ModelTypeModel, Format: "safetensors", BaseModel: &base}, false},
		{"wrong base", Artifact{Type: api.ModelTypeLoRAAdapter, Format: "safetensors", BaseModel: &api.ModelReference{Name: "other"}}, false},
		{"wrong scope", Artifact{Type: api.ModelTypeLoRAAdapter, Format: "safetensors", BaseModel: &api.ModelReference{Kind: "ClusterModel", Name: "base"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidateAdapter(tc.artifact, revisions) == nil; got != tc.valid {
				t.Fatalf("accepted=%v", got)
			}
		})
	}
}

func TestCPUThreadsRespectContainerQuota(t *testing.T) {
	pin := "image@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct{ cpu, want string }{{"250m", "1"}, {"1", "1"}, {"1500m", "1"}, {"4", "4"}} {
		t.Run(tc.cpu, func(t *testing.T) {
			e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "cpu", Namespace: "tenant-a", UID: "cpu"}}
			compute := core.Compute{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(tc.cpu)}}}
			d, _, err := RenderRevision(e, "base", "tenant-a", Artifact{Digest: "sha256:" + strings.Repeat("b", 64), Format: "safetensors"}, nil, compute, 1, core.Options{Images: core.Images{Downloader: pin, VLLMCPU: pin}})
			if err != nil {
				t.Fatal(err)
			}
			env := map[string]string{}
			for _, v := range d.Spec.Template.Spec.Containers[0].Env {
				env[v.Name] = v.Value
			}
			if env["OMP_NUM_THREADS"] != tc.want || env["VLLM_CPU_OMP_THREADS_BIND"] != "nobind" {
				t.Fatalf("CPU thread policy: %v", env)
			}
		})
	}
}

func TestCPUKVCacheOverride(t *testing.T) {
	pin := "image@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name    string
		size    uint
		gpu     bool
		backend api.InferenceBackend
		want    string
	}{
		{"automatic", 0, false, api.BackendVLLM, ""},
		{"explicit", 1, false, api.BackendVLLM, "1"},
		{"gpu", 1, true, api.BackendVLLM, ""},
		{"triton", 1, false, api.BackendTriton, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{UID: "cache"}, Spec: api.InferenceEndpointSpec{Backend: tc.backend}}
			if tc.gpu {
				e.Spec.GPU = &api.GPURequest{Class: "gpu", Count: 1}
			}
			format := api.ModelFormat("safetensors")
			if tc.backend == api.BackendTriton {
				format = "onnx"
			}
			d, _, err := RenderRevision(e, "base", "tenant-a", Artifact{Digest: "sha256:" + strings.Repeat("b", 64), Format: format}, nil, core.Compute{}, 1, core.Options{VLLMCPUKVCacheGiB: tc.size, Images: core.Images{Downloader: pin, VLLMCPU: pin, VLLMGPU: pin, Triton: pin}})
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, env := range d.Spec.Template.Spec.Containers[0].Env {
				if env.Name == "VLLM_CPU_KVCACHE_SPACE" {
					got = env.Value
				}
			}
			if got != tc.want {
				t.Fatalf("KV cache override %q, want %q", got, tc.want)
			}
		})
	}
}
