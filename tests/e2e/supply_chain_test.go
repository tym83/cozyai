//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
)

func assetAction(t *testing.T, r *result, config map[string]any, action string) map[string]any {
	t.Helper()
	cfg := map[string]any{}
	for k, v := range config {
		cfg[k] = v
	}
	cfg["action"] = action
	raw := pythonJob(t, r, assetsScript, cfg, "", 15*time.Minute)
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil {
		t.Fatal("invalid asset job result")
	}
	return result
}

func clonedModel(t *testing.T, r *result, tenant string, pickle bool, remoteCode string) (*crFixture, map[string]any) {
	t.Helper()
	api := resourceClient(t, managementConfig(t), "", "clustermodels")
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	base, err := api.Get(ctx, "e2e-qwen", metav1.GetOptions{})
	if err != nil {
		t.Fatal("base Model unavailable")
	}
	uri, _, _ := unstructured.NestedString(base.Object, "status", "storageURI")
	location, err := url.Parse(uri)
	if err != nil || location.Scheme != "s3" {
		t.Fatal("approved base artifact unavailable")
	}
	cfg := bucketConfig(t)
	if location.Host != cfg["bucket"] {
		t.Fatal("base artifact bucket mismatch")
	}
	cfg["sourcePrefix"] = strings.TrimSuffix(strings.Trim(location.Path, "/"), "/weights")
	cfg["pickle"] = pickle
	cfg["remoteCode"] = remoteCode
	assetAction(t, r, cfg, "clone")
	t.Cleanup(func() { assetAction(t, r, cfg, "delete") })
	secret := bucketSourceSecret(t, tenant, cfg)
	model := createCR(t, tenant, "models", "Model", map[string]any{"format": "safetensors", "trustRemoteCode": remoteCode != "", "source": map[string]any{"s3": map[string]any{"url": fmt.Sprintf("s3://%s/%s", cfg["bucket"], cfg["prefix"]), "endpoint": cfg["endpoint"], "credentialsSecretName": secret}}})
	return model, cfg
}

func modelEndpoint(t *testing.T, model *crFixture) *crFixture {
	return createCR(t, model.tenant, "inferenceendpoints", "InferenceEndpoint", map[string]any{"backend": "vllm", "cpu": map[string]any{"cpu": "1", "memory": "8Gi"}, "engine": map[string]any{"maxModelLen": int64(512)}, "revisions": []any{map[string]any{"name": "base", "model": map[string]any{"kind": "Model", "name": model.name}, "weight": int64(100)}}, "scaling": map[string]any{"minReplicas": int64(1), "maxReplicas": int64(1), "idleTimeout": "30s"}, "publish": map[string]any{"name": model.name, "visibility": "tenant"}})
}

func unapprovedEndpoint(t *testing.T, model *crFixture) *crFixture {
	f := modelEndpoint(t, model)
	poll(t, "unapproved model denied", 3*time.Minute, func() bool {
		obj := f.get()
		reason, _, _ := unstructured.NestedString(obj.Object, "status", "reason")
		state, _, _ := unstructured.NestedString(obj.Object, "status", "state")
		if state == "Ready" {
			t.Fatal("unapproved model activated")
		}
		return reason == "Unapproved"
	})
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
	defer c()
	pods, err := k.CoreV1().Pods("tenant-aiprov").List(ctx, metav1.ListOptions{LabelSelector: "ai.aenix.io/endpoint=" + f.name})
	if err != nil {
		t.Fatal(err)
	}
	if len(pods.Items) != 0 {
		t.Fatal("unapproved serving pods were created")
	}
	if model.tenant != "tenant-aiprov" {
		raw, err := cp(strings.TrimPrefix(model.tenant, "tenant-"), nil, "-n", model.tenant, "get", "pods", "-l", "ai.aenix.io/endpoint="+f.name, "-o", "json")
		if err != nil {
			t.Fatal(err)
		}
		var list struct{ Items []json.RawMessage }
		if json.Unmarshal(raw, &list) != nil || len(list.Items) != 0 {
			t.Fatal("unapproved workload pods were created")
		}
	}
	return f
}

func supplyChain(t *testing.T, r *result) {
	t.Run("pickle", func(t *testing.T) {
		model, _ := clonedModel(t, r, "tenant-aicust1", true, "")
		model.phase("Rejected")
		unapprovedEndpoint(t, model)
		r.Measured["pickleActivation"] = false
	})
	t.Run("remote-without-approval", func(t *testing.T) {
		model, _ := clonedModel(t, r, "tenant-aicust1", false, "from transformers import Qwen2Config\nclass E2EConfig(Qwen2Config):\n    pass\n")
		poll(t, "remote code awaits approval", 10*time.Minute, func() bool {
			obj := model.get()
			phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
			digest, _, _ := unstructured.NestedString(obj.Object, "status", "digest")
			if phase == "Ready" {
				t.Fatal("remote code approved without provider approval")
			}
			return digest != ""
		})
		unapprovedEndpoint(t, model)
		r.Measured["unapprovedRemoteActivation"] = false
	})
	t.Run("tampered-artifact", func(t *testing.T) {
		model, cfg := clonedModel(t, r, "tenant-aicust1", false, "")
		digest := approveModel(t, model, false)
		obj := model.get()
		scan, _, _ := unstructured.NestedString(obj.Object, "status", "scan", "result")
		if scan != "Passed" {
			t.Fatal("safe model has no passing scan")
		}
		uri, _, _ := unstructured.NestedString(obj.Object, "status", "storageURI")
		u, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		cfg["targetPrefix"] = strings.TrimSuffix(strings.Trim(u.Path, "/"), "/weights")
		inspection := assetAction(t, r, cfg, "inspect")
		if inspection["manifestSHA256"] != strings.TrimPrefix(digest, "sha256:") || inspection["bomFormat"] != "CycloneDX" {
			t.Fatal("AI-BOM or manifest digest invalid")
		}
		r.Measured["artifactInspection"] = inspection
		control := modelEndpoint(t, model)
		endpointState(t, control.api, control.name, "Ready", 10*time.Minute)
		key, _, _ := issueKey(t, "tenant-aicust1", nil, nil)
		ctx, c := context.WithTimeout(context.Background(), 2*time.Minute)
		code, _, err := tenantRequest(ctx, "tenant-aicust1", key, "POST", "/v1/chat/completions", map[string]any{"model": model.name, "messages": []any{map[string]any{"role": "user", "content": "Hello"}}, "max_tokens": 8})
		c()
		if err != nil || code != 200 {
			t.Fatal("untampered model positive control failed")
		}
		control.remove()
		if t.Failed() {
			t.FailNow()
		}
		assetAction(t, r, cfg, "tamper")
		t.Cleanup(func() { assetAction(t, r, cfg, "restore") })
		endpoint := modelEndpoint(t, model)
		poll(t, "digest mismatch prevents engine start", 5*time.Minute, func() bool {
			obj := endpoint.get()
			state, _, _ := unstructured.NestedString(obj.Object, "status", "state")
			reason, _, _ := unstructured.NestedString(obj.Object, "status", "reason")
			if state == "Ready" {
				t.Fatal("tampered model activated")
			}
			return state == "Failed" && reason == "ModelLoad"
		})
		raw, err := cp("aicust1", nil, "-n", "tenant-aicust1", "get", "pods", "-l", "ai.aenix.io/endpoint="+endpoint.name, "-o", "json")
		if err != nil {
			t.Fatal(err)
		}
		var pods corev1.PodList
		if json.Unmarshal(raw, &pods) != nil {
			t.Fatal("invalid serving Pod evidence")
		}
		mismatch := false
		for _, pod := range pods.Items {
			for _, container := range pod.Spec.InitContainers {
				log, err := cp("aicust1", nil, "-n", pod.Namespace, "logs", pod.Name, "-c", container.Name, "--limit-bytes=65536")
				if err != nil {
					continue
				}
				text := strings.ToLower(string(log))
				if strings.Contains(text, "mismatch") && (strings.Contains(text, "digest") || strings.Contains(text, "sha256") || strings.Contains(text, "hash") || strings.Contains(text, "checksum")) {
					mismatch = true
				}
			}
		}
		r.Measured["digestMismatchDiagnostic"] = mismatch
		if !mismatch {
			t.Error("generic ModelLoad failure is insufficient; verifier mismatch evidence missing")
		}
		r.Measured["tamperedActivation"] = false
	})
}
func init() { drivers["A1"] = supplyChain }
