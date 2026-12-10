//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
)

func keySecrecy(t *testing.T, r *result) {
	tenant := "tenant-aicust1"
	material, id, _ := issueKey(t, tenant, nil, nil)
	destination := fmt.Sprintf("e2e-consumer-%d", time.Now().UnixNano())
	cr := createCR(t, tenant, "apikeys", "APIKey", map[string]any{"owner": map[string]any{"kind": "service", "name": "e2e-consumer"}, "secretTarget": map[string]any{"cluster": "management", "name": destination, "key": "OPENAI_API_KEY"}})
	cr.phase("Active")
	admin, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	secret, err := admin.CoreV1().Secrets(tenant).Get(ctx, destination, metav1.GetOptions{})
	if err != nil || len(secret.Data["OPENAI_API_KEY"]) == 0 {
		t.Fatal("consumer key not delivered to intended Secret")
	}
	consumer := string(secret.Data["OPENAI_API_KEY"])
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if err := admin.CoreV1().Secrets(tenant).Delete(ctx, destination, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Error("consumer Secret cleanup failed")
		}
	})
	check := func(t *testing.T, body []byte) {
		t.Helper()
		for _, value := range []string{material, consumer} {
			if bytes.Contains(body, []byte(value)) || bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString([]byte(value)))) {
				t.Fatal("key material disclosed (redacted)")
			}
		}
	}
	checks := 0
	for _, actor := range []struct{ tenant, role string }{{tenant, "tenant-admin"}, {tenant, "tenant-viewer"}, {"tenant-aicust2", "tenant-admin"}} {
		t.Run(actor.tenant+"/"+actor.role, func(t *testing.T) {
			cfg := realIdentity(t, actor.tenant, actor.role)
			for _, path := range []string{"/admin/v1/keys", "/admin/v1/keys/" + id, "/admin/v1/keys/" + id + "?format=manifest"} {
				ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
				code, raw, err := tenantRequest(ctx, tenant, cfg.BearerToken, "GET", path, nil)
				c()
				if err != nil {
					t.Fatal(err)
				}
				if code != 200 && code != 403 {
					t.Fatalf("key retrieval HTTP %d", code)
				}
				check(t, raw)
				checks++
			}
			ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
			defer c()
			obj, err := resourceClient(t, cfg, tenant, "apikeys").Get(ctx, cr.name, metav1.GetOptions{})
			if err != nil && !apierrors.IsForbidden(err) {
				t.Fatal(err)
			}
			if obj != nil {
				raw, _ := json.Marshal(obj)
				check(t, raw)
			}
			checks++
			client, err := kubernetes.NewForConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			read, err := client.CoreV1().Secrets(tenant).Get(ctx, destination, metav1.GetOptions{})
			if !apierrors.IsForbidden(err) {
				if read != nil {
					raw, _ := json.Marshal(read)
					check(t, raw)
				}
				t.Error("tenant can read provider-delivered consumer Secret")
			}
			checks++
		})
	}
	r.Measured["retrievalChecks"] = checks
	obj := cr.get()
	raw, _ := json.Marshal(obj)
	check(t, raw)
	prefix, _, _ := unstructured.NestedString(obj.Object, "status", "prefix")
	r.Measured["publicPrefixLength"] = len(prefix)
	r.Status = "partial"
	r.Reason = "Cozystack application and rendered portal paths are not yet available; API/CR/Secret coverage only"
}
func init() { drivers["S1"] = keySecrecy }
