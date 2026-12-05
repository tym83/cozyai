//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

func fluxFixture(t *testing.T, path string, remote bool) {
	t.Helper()
	client, err := dynamic.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	namespace := "cozy-ai"
	if remote {
		namespace = "tenant-aicust1"
	}
	name := fmt.Sprintf("e2e-flux-%d", time.Now().UnixNano())
	source := client.Resource(schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"}).Namespace(namespace)
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	_, err = source.Create(ctx, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository", "metadata": map[string]any{"name": name, "namespace": namespace}, "spec": map[string]any{"interval": "10s", "url": "https://github.com/tym83/cozyai", "ref": map[string]any{"branch": "feat/e2e"}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if err := source.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Error("Flux source cleanup failed")
		}
	})
	resource := schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	kind := "Kustomization"
	spec := map[string]any{"interval": "10s", "timeout": "3m", "path": "./tests/e2e/fixtures/gitops/" + path, "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": name}, "wait": false}
	metadata := map[string]any{"name": name, "namespace": namespace}
	if remote {
		// Use the stand's working remote HelmRelease shard: a tenant-labelled
		// Kustomization remained unreconciled. Store Helm state outside the rebuilt NS.
		resource = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
		kind = "HelmRelease"
		metadata["labels"] = map[string]any{"sharding.fluxcd.io/key": "tenants"}
		spec = map[string]any{
			"interval": "10s", "timeout": "3m", "releaseName": name,
			"targetNamespace": "cozy-ai-system", "storageNamespace": "cozy-ai-system",
			"kubeConfig":     map[string]any{"secretRef": map[string]any{"name": "computeplane-cluster-admin-kubeconfig", "key": "super-admin.svc"}},
			"chart":          map[string]any{"spec": map[string]any{"chart": "./tests/e2e/fixtures/gitops/" + path, "reconcileStrategy": "Revision", "sourceRef": map[string]any{"kind": "GitRepository", "name": name}}},
			"driftDetection": map[string]any{"mode": "enabled"},
		}
	}
	api := client.Resource(resource).Namespace(namespace)
	_, err = api.Create(ctx, &unstructured.Unstructured{Object: map[string]any{"apiVersion": resource.GroupVersion().String(), "kind": kind, "metadata": metadata, "spec": spec}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if err := api.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Error("Flux fixture cleanup failed")
		}
	})
	poll(t, "GitOps fixture reconciles pinned source content", 5*time.Minute, func() bool {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		obj, err := api.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		for _, raw := range conditions {
			condition, _ := raw.(map[string]any)
			if condition["type"] == "Ready" && condition["status"] == "True" {
				return true
			}
		}
		return false
	})
}

func consumerKey(t *testing.T, namespace string) string {
	t.Helper()
	var key string
	poll(t, "consumer Secret delivered", 3*time.Minute, func() bool {
		raw, err := cp("aicust1", nil, "-n", namespace, "get", "secret", "consumer-key", "-o", "json")
		if err != nil {
			return false
		}
		var secret struct{ Data map[string]string }
		if json.Unmarshal(raw, &secret) != nil {
			return false
		}
		decoded, err := base64.StdEncoding.DecodeString(secret.Data["OPENAI_API_KEY"])
		key = string(decoded)
		return err == nil && key != ""
	})
	return key
}

func keyHTTP(t *testing.T, key string) int {
	t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
	defer c()
	code, _, err := tenantRequest(ctx, "tenant-aicust1", key, "GET", "/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func gitopsRebuild(t *testing.T, r *result) {
	fluxFixture(t, "workload", true)
	fluxFixture(t, "rebuild", false)
	old := consumerKey(t, "cozyai-e2e-rebuild")
	if keyHTTP(t, old) != 200 {
		t.Fatal("initial consumer key is not active")
	}
	config := func() string {
		raw, err := cp("aicust1", nil, "-n", "cozyai-e2e-rebuild", "get", "configmap", "declared-consumer", "-o", "json")
		if err != nil {
			t.Fatal(err)
		}
		var cm struct{ Data map[string]string }
		if json.Unmarshal(raw, &cm) != nil {
			t.Fatal("invalid declared ConfigMap")
		}
		data, _ := json.Marshal(cm.Data)
		digest := sha256.Sum256(data)
		return hex.EncodeToString(digest[:])
	}
	before := config()
	api := resourceClient(t, managementConfig(t), "tenant-aicust1", "apikeys")
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	obj, err := api.Get(ctx, "e2e-g6-consumer", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
	specBytes, _ := json.Marshal(spec)
	if _, err = cp("aicust1", nil, "delete", "namespace", "cozyai-e2e-rebuild", "--wait=true", "--timeout=60s"); err != nil {
		t.Fatal("isolated workload namespace deletion failed")
	}
	fresh := consumerKey(t, "cozyai-e2e-rebuild")
	if fresh == old {
		t.Error("rebuild reused old consumer key")
	}
	poll(t, "old key revoked and rebuilt key active", 5*time.Second, func() bool { return keyHTTP(t, old) == 401 && keyHTTP(t, fresh) == 200 })
	after := config()
	if before != after {
		t.Error("GitOps consumer configuration changed")
	}
	obj, err = api.Get(context.Background(), "e2e-g6-consumer", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec, _, _ = unstructured.NestedMap(obj.Object, "spec")
	afterSpec, _ := json.Marshal(spec)
	if !bytes.Equal(specBytes, afterSpec) {
		t.Error("declared key spec changed during rebuild")
	}
	first, second := sha256.Sum256([]byte(old)), sha256.Sum256([]byte(fresh))
	r.Measured["configSHA256"] = after
	r.Measured["oldKeyFingerprint"] = hex.EncodeToString(first[:])
	r.Measured["newKeyFingerprint"] = hex.EncodeToString(second[:])
}

func gitopsOwnership(t *testing.T, r *result) {
	token := realIdentity(t, "tenant-aicust1", "tenant-admin").BearerToken
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	code, raw, err := tenantRequest(ctx, "tenant-aicust1", token, "POST", "/admin/v1/keys", map[string]any{"name": "e2e-g7-handoff", "spec": map[string]any{"owner": map[string]any{"kind": "service", "name": "e2e"}, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}})
	if err != nil || code != 201 {
		t.Fatal("API key fixture creation failed")
	}
	var created struct{ ID, Key string }
	if json.Unmarshal(raw, &created) != nil || created.ID == "" {
		t.Fatal("invalid key creation")
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		code, _, err := tenantRequest(ctx, "tenant-aicust1", token, "DELETE", "/admin/v1/keys/"+created.ID, nil)
		if err != nil || (code != 204 && code != 404 && code != 409) {
			t.Error("handoff API key cleanup failed")
		}
	})
	code, raw, err = tenantRequest(ctx, "tenant-aicust1", token, "GET", "/admin/v1/keys/"+created.ID+"?format=manifest", nil)
	if err != nil || code != 200 {
		t.Fatal("API-created key export failed")
	}
	var exported map[string]any
	if json.Unmarshal(raw, &exported) != nil {
		t.Fatal("invalid exported manifest")
	}
	exportSanitized := true
	for _, field := range []string{"status", "uid", "resourceVersion", "managedFields"} {
		if exported[field] != nil {
			exportSanitized = false
			t.Error("export contains runtime field", field)
		}
	}
	metadata, _ := exported["metadata"].(map[string]any)
	for _, field := range []string{"uid", "resourceVersion", "managedFields"} {
		if metadata[field] != nil {
			exportSanitized = false
			t.Error("export metadata contains runtime field", field)
		}
	}
	if bytes.Contains(raw, []byte(created.Key)) {
		t.Fatal("export disclosed key material")
	}
	// The committed handoff manifest keeps owner/name and chooses a workload
	// secretTarget; only Flux writes the managed object.
	fluxFixture(t, "workload", true)
	fluxFixture(t, "handoff", false)
	key := consumerKey(t, "cozyai-e2e-handoff")
	if keyHTTP(t, key) != 200 {
		t.Fatal("GitOps consumer key inactive")
	}
	api := resourceClient(t, managementConfig(t), "tenant-aicust1", "apikeys")
	obj, err := api.Get(context.Background(), "e2e-g7-handoff", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id, _, _ := unstructured.NestedString(obj.Object, "status", "keyID")
	if id == "" {
		t.Fatal("GitOps projection missing")
	}
	writeStatuses := map[string]int{}
	for source, keyID := range map[string]string{"apiIssued": created.ID, "gitopsProjected": id} {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		code, raw, err := tenantRequest(ctx, "tenant-aicust1", token, "DELETE", "/admin/v1/keys/"+keyID, nil)
		c()
		writeStatuses[source] = code
		if err != nil || code != 409 || !bytes.Contains(raw, []byte("managed_by_gitops")) {
			t.Errorf("GitOps handoff write HTTP %d; expected 409 managed_by_gitops", code)
		}
	}
	r.Measured["exportSanitized"] = exportSanitized
	r.Measured["managedWriteHTTP"] = writeStatuses
}
func init() { drivers["G6"] = gitopsRebuild; drivers["G7"] = gitopsOwnership }
