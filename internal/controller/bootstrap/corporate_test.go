package bootstrap

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/strategicpatch"

	"github.com/tym83/cozyai/internal/security"
)

func TestCorporatePostRendererPreservesChartFields(t *testing.T) {
	policy := security.WorkloadPolicy{BundleFile: "/bank.pem", HTTPSProxy: "http://proxy.bank:3128", PrivateOnly: true, IngressClass: "bank-internal"}
	for _, chart := range []string{"kueue", "agent-sandbox", "spegel", "meter-agent"} {
		t.Run(chart, func(t *testing.T) {
			patches, err := corporatePatches(chart, nil, policy)
			if err != nil {
				t.Fatal(err)
			}
			patch := patches[0].(map[string]any)["patch"].(string)
			var obj map[string]any
			if err := json.Unmarshal([]byte(patch), &obj); err != nil {
				t.Fatal(err)
			}
			containers, _, _ := unstructured.NestedSlice(obj, "spec", "template", "spec", "containers")
			name := containers[0].(map[string]any)["name"]
			original := map[string]any{"apiVersion": "apps/v1", "kind": obj["kind"], "metadata": map[string]any{"name": "original"}, "spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": name, "image": "approved@sha256:abc", "args": []any{"--existing"}, "env": []any{map[string]any{"name": "NODE_IP", "value": "10.0.0.1"}, map[string]any{"name": "HTTPS_PROXY", "value": "untrusted"}}, "volumeMounts": []any{map[string]any{"name": "token", "mountPath": "/token"}}}}, "volumes": []any{map[string]any{"name": "token", "secret": map[string]any{"secretName": "token"}}}}}}}
			raw, _ := json.Marshal(original)
			merged, err := strategicpatch.StrategicMergePatch(raw, []byte(patch), appsv1.Deployment{})
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(merged, &obj); err != nil {
				t.Fatal(err)
			}
			cs, _, _ := unstructured.NestedSlice(obj, "spec", "template", "spec", "containers")
			c := cs[0].(map[string]any)
			if c["image"] != "approved@sha256:abc" || len(c["args"].([]any)) != 1 || len(c["volumeMounts"].([]any)) != 2 {
				t.Fatal(c)
			}
			env := map[string]string{}
			for _, v := range c["env"].([]any) {
				e := v.(map[string]any)
				env[e["name"].(string)] = e["value"].(string)
			}
			if env["NODE_IP"] != "10.0.0.1" || env["HTTPS_PROXY"] != policy.HTTPSProxy || env["SSL_CERT_FILE"] != "/etc/cozyai/corporate-ca/ca-bundle.crt" {
				t.Fatal(env)
			}
			if chart == "spegel" {
				init, _, _ := unstructured.NestedSlice(obj, "spec", "template", "spec", "initContainers")
				if len(init) != 1 || len(init[0].(map[string]any)["env"].([]any)) == 0 {
					t.Fatal(init)
				}
			}
		})
	}
	// Do not create an image-less init container when the chart disables it.
	patches, err := corporatePatches("spegel", map[string]any{"spegel": map[string]any{"containerdMirrorAdd": false}}, policy)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	_ = json.Unmarshal([]byte(patches[0].(map[string]any)["patch"].(string)), &obj)
	if _, found, _ := unstructured.NestedSlice(obj, "spec", "template", "spec", "initContainers"); found {
		t.Fatal("invented init container")
	}
	if _, err := corporatePatches("meter-agent", nil, security.WorkloadPolicy{PrivateOnly: true}); err == nil {
		t.Fatal("accepted invalid private mode")
	}
}

func TestFluxCorporatePatchTargets(t *testing.T) {
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skip("kubectl kustomize is exercised by the bank e2e runner")
	}
	for _, test := range []struct{ chart, kind, name, container string }{
		{"kueue", "Deployment", "cozyai-kueue-controller-manager", "manager"},
		{"agent-sandbox", "Deployment", "agent-sandbox-controller", "agent-sandbox-controller"},
		{"meter-agent", "StatefulSet", "cozyai-meter-agent", "agent"},
		{"spegel", "DaemonSet", "cozyai-spegel", "registry"},
	} {
		t.Run(test.chart, func(t *testing.T) {
			dir := t.TempDir()
			patches, err := corporatePatches(test.chart, map[string]any{"spegel": map[string]any{"containerdMirrorAdd": false}}, security.WorkloadPolicy{HTTPSProxy: "http://proxy.bank:3128", BundleFile: "/bank.pem"})
			if err != nil {
				t.Fatal(err)
			}
			resource := map[string]any{"apiVersion": "apps/v1", "kind": test.kind, "metadata": map[string]any{"name": test.name, "labels": map[string]any{"app.kubernetes.io/component": "spegel"}}, "spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": test.container, "image": "bank/image:1"}}}}}}
			for name, value := range map[string]any{"resource.json": resource, "kustomization.yaml": map[string]any{"apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization", "resources": []string{"resource.json"}, "patches": patches}} {
				data, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := exec.CommandContext(t.Context(), kubectl, "kustomize", dir).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if !strings.Contains(string(out), "name: "+test.name) || strings.Contains(string(out), "corporate-policy") || !strings.Contains(string(out), "http://proxy.bank:3128") {
				t.Fatalf("target missed or renamed: %s", out)
			}
		})
	}
}
