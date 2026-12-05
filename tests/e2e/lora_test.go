//go:build e2e

package e2e

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
)

//go:embed jobs/assets.py
var assetsScript string

func bucketConfig(t *testing.T) map[string]any {
	t.Helper()
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
	defer c()
	secret, err := k.CoreV1().Secrets("tenant-aiprov").Get(ctx, "bucket-cozyai-models-controller-credentials", metav1.GetOptions{})
	if err != nil {
		t.Fatal("model bucket credentials unavailable")
	}
	endpoint := string(secret.Data["endpoint"])
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	return map[string]any{"endpoint": endpoint, "bucket": string(secret.Data["bucketName"]), "accessKey": string(secret.Data["accessKey"]), "secretKey": string(secret.Data["secretKey"]), "prefix": fmt.Sprintf("e2e-fixtures/%d", time.Now().UnixNano())}
}

func bucketSourceSecret(t *testing.T, tenant string, cfg map[string]any) string {
	t.Helper()
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("e2e-source-%d", time.Now().UnixNano())
	ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
	defer c()
	_, err = k.CoreV1().Secrets(tenant).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, StringData: map[string]string{"AWS_ACCESS_KEY_ID": cfg["accessKey"].(string), "AWS_SECRET_ACCESS_KEY": cfg["secretKey"].(string)}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal("source credential creation failed")
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		if err := k.CoreV1().Secrets(tenant).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Error("source credential cleanup failed")
		}
	})
	return name
}

func approveModel(t *testing.T, f *crFixture, remote bool) string {
	t.Helper()
	digest := ""
	poll(t, "model scanned digest", 10*time.Minute, func() bool {
		obj := f.get()
		digest, _, _ = unstructured.NestedString(obj.Object, "status", "digest")
		return strings.HasPrefix(digest, "sha256:")
	})
	createCR(t, f.tenant, "modelapprovals", "ModelApproval", map[string]any{"model": map[string]any{"kind": "Model", "name": f.name}, "digest": digest, "approvedBy": "provider/e2e", "trustRemoteCode": remote, "reason": "Bounded acceptance fixture", "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	f.phase("Ready")
	return digest
}

func lora(t *testing.T, r *result) {
	cfg := bucketConfig(t)
	raw, err := os.ReadFile("fixtures/adapters.lock.json")
	if err != nil {
		t.Fatal(err)
	}
	var lock map[string]struct{ Revision, Base string }
	if json.Unmarshal(raw, &lock) != nil || len(lock) != 2 {
		t.Fatal("two adapter sources must be pinned")
	}
	repos := []string{}
	for repo := range lock {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	adapters := []any{}
	for _, repo := range repos {
		a := lock[repo]
		if a.Base != "Qwen/Qwen2.5-0.5B-Instruct" || len(a.Revision) != 40 {
			t.Fatal("incompatible adapter lock")
		}
		adapters = append(adapters, map[string]any{"repo": repo, "revision": a.Revision})
	}
	cfg["adapters"] = adapters
	cfg["action"] = "adapters"
	pythonJob(t, r, assetsScript, cfg, "", 10*time.Minute)
	t.Cleanup(func() {
		cleanup := map[string]any{}
		for k, v := range cfg {
			cleanup[k] = v
		}
		cleanup["action"] = "delete"
		pythonJob(t, r, assetsScript, cleanup, "", 5*time.Minute)
	})
	secret := bucketSourceSecret(t, "tenant-aicust1", cfg)
	models := []*crFixture{}
	digests := []string{}
	for i := 0; i < 2; i++ {
		f := createCR(t, "tenant-aicust1", "models", "Model", map[string]any{"type": "lora-adapter", "format": "safetensors", "baseModel": map[string]any{"kind": "ClusterModel", "name": "e2e-qwen"}, "source": map[string]any{"s3": map[string]any{"url": fmt.Sprintf("s3://%s/%s/%d", cfg["bucket"], cfg["prefix"], i), "endpoint": cfg["endpoint"], "credentialsSecretName": secret}}})
		models = append(models, f)
		digests = append(digests, approveModel(t, f, false))
	}
	if digests[0] == digests[1] {
		t.Fatal("adapter fixtures must have distinct artifact digests")
	}
	names := []string{models[0].name + "-adapter", models[1].name + "-adapter"}
	api, name := inferenceFixtureForTenant(t, "tenant-aicust1", "a10", func(spec map[string]any) {
		spec["loraAdapters"] = []any{map[string]any{"name": names[0], "model": map[string]any{"kind": "Model", "name": models[0].name}}, map[string]any{"name": names[1], "model": map[string]any{"kind": "Model", "name": models[1].name}}}
	})
	endpointState(t, api, name, "Idle", 5*time.Minute)
	key, id, _ := issueKey(t, "tenant-aicust1", names, nil)
	client := sdkClient(key)
	for _, model := range names {
		ctx, c := context.WithTimeout(context.Background(), 3*time.Minute)
		response, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{Model: model, Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Say hello")}, MaxTokens: openai.Int(16)})
		c()
		if err != nil || len(response.Choices) == 0 || response.Model != model {
			t.Fatal("adapter routing response mismatch")
		}
	}
	db := usageDB(t)
	poll(t, "two adapter usage identities", time.Minute, func() bool {
		var count int
		return db.QueryRow(context.Background(), `SELECT count(DISTINCT model) FROM usage_events WHERE key_id=$1 AND model=ANY($2)`, id, names).Scan(&count) == nil && count == 2
	})
	r.Measured["adapterNames"] = names
	r.Measured["adapterDigests"] = digests
}
func init() { drivers["A10"] = lora }
