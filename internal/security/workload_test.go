package security

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestWorkloadInjection(t *testing.T) {
	for _, kind := range []string{"Pod", "Deployment", "Job", "SandboxWarmPool", "TrainJob"} {
		t.Run(kind, func(t *testing.T) {
			pod := map[string]any{"containers": []any{map[string]any{"name": "main", "env": []any{map[string]any{"name": "HTTPS_PROXY", "value": "bypass"}}}}, "initContainers": []any{map[string]any{"name": "init"}}}
			spec := pod
			if kind != "Pod" {
				spec = map[string]any{"podTemplate": map[string]any{"spec": pod}}
			}
			u := &unstructured.Unstructured{Object: map[string]any{"kind": kind, "spec": spec}}
			p := WorkloadPolicy{HTTPSProxy: "http://proxy.internal:3128", BundleFile: "/mounted/bundle", NoProxy: ".svc"}
			found, e := p.Mutate(u)
			if e != nil || !found {
				t.Fatal(found, e)
			}
			once := u.DeepCopy()
			_, e = p.Mutate(u)
			if e != nil || !reflect.DeepEqual(once, u) {
				t.Fatal("not idempotent", e)
			}
			for _, group := range []string{"containers", "initContainers"} {
				c := pod[group].([]any)[0].(map[string]any)
				env := c["env"].([]any)
				seen := map[string]string{}
				for _, v := range env {
					m := v.(map[string]any)
					seen[m["name"].(string)] = m["value"].(string)
				}
				if seen["HTTPS_PROXY"] != p.HTTPSProxy || seen["SSL_CERT_FILE"] == "" || seen["SSL_CERT_DIR"] != "/etc/cozyai/corporate-ca" {
					t.Fatal(seen)
				}
			}
		})
	}
}

func TestPrivatePolicy(t *testing.T) {
	for _, tc := range []struct {
		s  string
		ok bool
	}{{"10.0.0.0/8", true}, {"172.16.0.0/12", true}, {"192.168.0.0/16", true}, {"fd00::/8", true}, {"10.0.0.0/7", false}, {"0.0.0.0/0", false}, {"8.8.8.8/32", false}, {"192.168.0.0/8", false}, {"::/0", false}} {
		if PrivateCIDR(tc.s) != tc.ok {
			t.Fatal(tc)
		}
	}
	p := WorkloadPolicy{PrivateOnly: true, IngressClass: "internal"}
	for _, typ := range []string{"NodePort", "LoadBalancer"} {
		u := &unstructured.Unstructured{Object: map[string]any{"kind": "Service", "spec": map[string]any{"type": typ}}}
		if _, e := p.Mutate(u); e == nil {
			t.Fatal("public service accepted")
		}
	}
	ingress := &unstructured.Unstructured{Object: map[string]any{"kind": "Ingress", "spec": map[string]any{"ingressClassName": "public"}}}
	if _, e := p.Mutate(ingress); e != nil {
		t.Fatal(e)
	}
	class, _, _ := unstructured.NestedString(ingress.Object, "spec", "ingressClassName")
	if class != "internal" {
		t.Fatal(class)
	}
	if e := (WorkloadPolicy{PrivateOnly: true}).Validate(); e == nil {
		t.Fatal("missing class accepted")
	}
}

func TestPrivateModeMalformedFailsClosed(t *testing.T) {
	for _, mode := range []string{"yes", "TRUE", "1"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("COZYAI_PRIVATE_ONLY", mode)
			if err := WorkloadPolicyFromEnv().Validate(); err == nil {
				t.Fatal("malformed private mode silently disabled policy")
			}
		})
	}
}
