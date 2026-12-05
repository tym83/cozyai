package inference

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
)

func TestExplicitBucketEgress(t *testing.T) {
	e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "endpoint", Namespace: "tenant"}}
	for _, tc := range []struct {
		name  string
		cidrs []string
		port  int32
		valid bool
	}{
		{"unset", nil, 443, false},
		{"internet", []string{"0.0.0.0/0"}, 443, false},
		{"invalid", []string{"bucket.example"}, 443, false},
		{"bad port", []string{"192.0.2.1/32"}, 0, false},
		{"explicit", []string{"192.0.2.1/32", "2001:db8::1/128"}, 443, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := core.Options{ModelBucketCIDRs: tc.cidrs, ModelBucketPort: tc.port, DNSNamespace: "kube-system"}
			p := NetworkPolicy(e, "tenant", opts)
			err := ConfigureEgress(p, opts)
			if (err == nil) != tc.valid {
				t.Fatalf("unexpected result: %v", err)
			}
			if tc.valid {
				if len(p.Spec.Egress) != 2 || len(p.Spec.Egress[0].To) != 2 {
					t.Fatal("unexpected egress")
				}
				dns := p.Spec.Egress[1].To[0]
				if dns.NamespaceSelector == nil || dns.PodSelector == nil {
					t.Fatal("DNS peer unconstrained")
				}
			}
		})
	}
}

func TestMonitorSelectsOnlyRevision(t *testing.T) {
	e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "e", Namespace: "tenant", UID: "uid"}}
	m := ServiceMonitor(e, "tenant", "blue")
	selector, _, err := unstructured.NestedString(m.Object, "spec", "selector", "matchLabels", "ai.aenix.io/revision-id")
	if err != nil || selector != RevisionName(e, "blue") {
		t.Fatal("incorrect revision selector", err)
	}
}

func TestMonitoringCannotReachServingPort(t *testing.T) {
	pin := "image@sha256:" + strings.Repeat("a", 64)
	opts := core.Options{WorkloadTelemetrySecret: "otel", WorkloadTelemetryCIDRs: []string{"192.0.2.2/32"}, ProviderNamespace: "provider", ServiceMonitors: true, MonitoringNamespace: "monitoring", ModelBucketCIDRs: []string{"192.0.2.1/32"}, ModelBucketPort: 443, Images: core.Images{VLLMCPU: pin, Downloader: pin, BackendProxy: pin}}
	e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "e", Namespace: "provider", UID: "uid"}}
	d, svc, err := RenderRevision(e, "r", "provider", Artifact{Digest: "sha256:" + strings.Repeat("b", 64), Format: "safetensors"}, nil, core.Compute{}, 1, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Spec.Template.Spec.Containers) != 2 || d.Spec.Template.Spec.Containers[1].Args[0] != "--metrics-proxy" {
		t.Fatal("missing metrics-only sidecar")
	}
	if len(d.Spec.Template.Spec.Containers[1].EnvFrom) != 1 || d.Spec.Template.Spec.Containers[1].EnvFrom[0].SecretRef.Name != "otel" {
		t.Fatal("metrics proxy missing telemetry Secret")
	}
	if svc.Spec.Ports[1].Port != 8085 || svc.Spec.Ports[1].TargetPort.IntVal != 8085 {
		t.Fatal("metrics Service exposes the engine")
	}
	policy := NetworkPolicy(e, "provider", opts)
	if err := ConfigureEgress(policy, opts); err != nil {
		t.Fatal(err)
	}
	monitoring := policy.Spec.Ingress[len(policy.Spec.Ingress)-1]
	if len(monitoring.Ports) != 1 || monitoring.Ports[0].Port.IntVal != 8085 {
		t.Fatal("monitoring peer can reach inference")
	}
}

func TestTelemetryEgressIsExplicit(t *testing.T) {
	for _, tc := range []struct {
		cidrs []string
		valid bool
	}{{nil, false}, {[]string{"0.0.0.0/0"}, false}, {[]string{"otel.example"}, false}, {[]string{"192.0.2.2/32"}, true}} {
		opts := core.Options{ModelBucketCIDRs: []string{"192.0.2.1/32"}, ModelBucketPort: 443, WorkloadTelemetrySecret: "otel", WorkloadTelemetryCIDRs: tc.cidrs}
		p := NetworkPolicy(&api.InferenceEndpoint{}, "tenant", opts)
		err := ConfigureEgress(p, opts)
		if (err == nil) != tc.valid {
			t.Fatalf("CIDRs %v: %v", tc.cidrs, err)
		}
		if tc.valid && (len(p.Spec.Egress) != 2 || p.Spec.Egress[1].Ports[0].Port.IntVal != 443 || p.Spec.Egress[1].To[0].IPBlock.CIDR != "192.0.2.2/32") {
			t.Fatal("unexpected telemetry grant")
		}
	}
}
