package inference

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"testing"
)

func TestExplicitBucketEgress(t *testing.T) {
	e := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "endpoint", Namespace: "tenant"}}
	for _, tc := range []struct {
		name  string
		cidrs []string
		port  int32
		valid bool
	}{
		{"unset", nil, 443, false}, {"internet", []string{"0.0.0.0/0"}, 443, false},
		{"invalid", []string{"bucket.example"}, 443, false}, {"bad port", []string{"192.0.2.1/32"}, 0, false},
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
