package inference

import (
	"strings"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRemoteIngressUsesAuthenticatedPort(t *testing.T) {
	pin := "image@sha256:" + strings.Repeat("a", 64)
	opts := core.Options{Domain: "example.test", WorkloadIngressClass: "nginx", WorkloadIngressIssuer: "issuer", WorkloadIngressNamespace: "ingress-nginx", Images: core.Images{Downloader: pin, VLLMCPU: pin, BackendProxy: pin}}
	e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "e", Namespace: "tenant", UID: "uid"}}
	d, svc, err := RenderRevision(e, "blue", "tenant", Artifact{Digest: "sha256:" + strings.Repeat("b", 64), Format: "safetensors"}, nil, core.Compute{}, 1, opts)
	if err != nil {
		t.Fatal(err)
	}
	ingress, address, err := ConfigureRemote(e, d, svc, "backend", opts)
	if err != nil {
		t.Fatal(err)
	}
	if address != "https://"+d.Name+".tenant.example.test" {
		t.Fatal(address)
	}
	if ingress.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Port.Number != 8084 {
		t.Fatal("ingress bypasses authentication")
	}
	if len(ingress.Spec.TLS) != 1 || ingress.Spec.TLS[0].Hosts[0] != strings.TrimPrefix(address, "https://") {
		t.Fatal("missing per-name TLS")
	}
	if d.Spec.Template.Spec.Containers[1].Name != "gateway-proxy" {
		t.Fatal("missing proxy")
	}
	policy := NetworkPolicy(e, "tenant", opts)
	AllowRemoteIngress(policy, opts)
	if len(policy.Spec.Ingress) != 1 || policy.Spec.Ingress[0].Ports[0].Port.IntVal != 8084 {
		t.Fatal("engine port exposed")
	}
	peer := policy.Spec.Ingress[0].From[0]
	if peer.PodSelector == nil || peer.NamespaceSelector == nil {
		t.Fatal("broad ingress peer")
	}
	opts.Domain = ""
	if _, _, err := ConfigureRemote(e, d, svc, "backend", opts); err == nil {
		t.Fatal("missing domain accepted")
	}
}
