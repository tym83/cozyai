package inference

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
)

func TestNIMRender(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "nim", Namespace: "tenant-a", UID: "uid"}, Spec: api.InferenceEndpointSpec{Backend: api.BackendNIM, GPU: &api.GPURequest{Class: "h100", Count: 1}, NIM: &api.NIMOptions{Image: "nvcr.io/nim/model@" + digest, Profile: strings.Repeat("b", 64), NGCSecretRef: api.SecretKeyRef{Name: "ngc", Key: "token"}, ImagePullSecret: "ngc-pull"}}}
	opts := core.Options{Images: core.Images{Downloader: "sync@" + digest}}
	a := Artifact{Digest: digest, Format: "safetensors"}
	d, svc, err := RenderRevision(e, "a", "tenant-a", a, nil, core.Compute{}, 1, opts)
	if err != nil {
		t.Fatal(err)
	}
	c := d.Spec.Template.Spec.Containers[0]
	if len(c.Command) != 0 || len(c.Args) != 0 || c.ReadinessProbe.HTTPGet.Path != "/v1/health/ready" || svc.Spec.Ports[0].Port != 8000 {
		t.Fatal("NIM entrypoint or routing changed")
	}
	env := map[string]string{}
	for _, v := range c.Env {
		env[v.Name] = v.Value
		if v.Name == "NGC_API_KEY" && (v.Value != "" || v.ValueFrom.SecretKeyRef.Name != "ngc") {
			t.Fatal("credential not referenced")
		}
	}
	for k, v := range map[string]string{"NIM_MODEL_PATH": "/models/base", "NIM_DISABLE_MODEL_DOWNLOAD": "true", "NIM_MODEL_PROFILE": strings.Repeat("b", 64)} {
		if env[k] != v {
			t.Fatalf("%s=%s", k, env[k])
		}
	}
	if len(d.Spec.Template.Spec.InitContainers) != 1 || d.Spec.Template.Labels[api.LabelBillable] != "true" || d.Spec.Template.Labels["ai.aenix.io/gpu-class"] != "h100" {
		t.Fatal("catalog verification or metering missing")
	}
	for _, mutate := range []func(){func() { e.Spec.NIM.Profile = "auto" }, func() { e.Spec.NIM.Image = "nvcr.io/nim/model:latest" }, func() { e.Spec.GPU = nil }} {
		old := e.DeepCopy()
		mutate()
		if _, _, err := RenderRevision(e, "a", "tenant-a", a, nil, core.Compute{}, 1, opts); err == nil {
			t.Fatal("invalid NIM admitted")
		}
		e = old
	}
}

func TestNIMCredentialsFailClosed(t *testing.T) {
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	opts := &api.NIMOptions{NGCSecretRef: api.SecretKeyRef{Name: "ngc", Key: "token"}, ImagePullSecret: "pull"}
	if err := validateNIMSecrets(t.Context(), c, "tenant", opts); err == nil {
		t.Fatal("missing secrets accepted")
	}
	for _, obj := range []client.Object{&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ngc", Namespace: "tenant"}, Data: map[string][]byte{"token": []byte("not-logged")}}, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pull", Namespace: "tenant"}, Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"nvcr.io":{}}}`)}}} {
		if err := c.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	if err := validateNIMSecrets(t.Context(), c, "tenant", opts); err != nil {
		t.Fatal(err)
	}
	if err := validateNIMSecrets(t.Context(), c, "other-tenant", opts); err == nil {
		t.Fatal("cross-tenant secrets accepted")
	}
}
