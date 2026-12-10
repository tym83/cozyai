//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

func keyRevocation(t *testing.T, r *result) {
	key, id, adminToken := issueKey(t, "tenant-aicust1", []string{"e2e-qwen"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	code, _, err := tenantRequest(ctx, "tenant-aicust1", key, "POST", "/v1/chat/completions", map[string]any{"model": "e2e-forbidden", "messages": []any{map[string]any{"role": "user", "content": "hello"}}})
	r.Measured["forbiddenStatus"] = code
	if err != nil || code != 403 {
		t.Errorf("forbidden model returned %d", code)
	}
	code, raw, err := tenantRequest(ctx, "tenant-aicust1", key, "GET", "/v1/models", nil)
	var models struct{ Data []struct{ ID string } }
	if err != nil || code != 200 || json.Unmarshal(raw, &models) != nil {
		t.Fatal("cannot inspect restricted model list")
	}
	if len(models.Data) != 1 {
		t.Fatal("restricted-key positive model-list control missing")
	}
	for _, m := range models.Data {
		if m.ID != "e2e-qwen" {
			t.Errorf("restricted key can list model %s", m.ID)
		}
	}
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	pods, err := k.CoreV1().Pods("cozy-ai").List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=cozyai-gateway"})
	if err != nil || len(pods.Items) < 2 {
		t.Fatal("multiple gateway replicas required")
	}
	ports := []int{}
	for _, p := range pods.Items {
		ports = append(ports, forward(t, "cozy-ai", "pod/"+p.Name, 8080))
	}
	for _, outage := range []bool{false, true} {
		t.Run(fmt.Sprint("databaseOutage=", outage), func(t *testing.T) {
			if outage {
				key, id, adminToken = issueKey(t, "tenant-aicust1", nil, nil)
			}
			for _, port := range ports {
				code, _, err := exchange(ctx, fmt.Sprintf("http://127.0.0.1:%d", port), "/v1/models", "GET", key, nil)
				if err != nil || code != 200 {
					t.Fatal("cannot warm replica key cache")
				}
				if outage {
					status, err := databaseReadProbe(port, adminToken, 3*time.Second)
					if err != nil || status != 200 {
						t.Fatal("database positive control failed before outage")
					}
				}
			}
			started := time.Now()
			code, _, err := tenantRequest(ctx, "tenant-aicust1", adminToken, "DELETE", "/admin/v1/keys/"+id, nil)
			if err != nil || (code != 200 && code != 204) {
				t.Fatal("key revocation failed")
			}
			if outage {
				denyGatewayDatabase(t)
				// An uncached key-list read must fail on each replica while its
				// cached authentication path remains responsive below.
				proof := make(chan bool, len(ports))
				for _, port := range ports {
					go func(port int) {
						status, err := databaseReadProbe(port, adminToken, time.Second)
						proof <- err != nil || status >= 500
					}(port)
				}
				for range ports {
					if !<-proof {
						t.Fatal("database deny policy did not interrupt an uncached replica read")
					}
				}
				r.Measured["databaseOutageVerifiedReplicas"] = len(ports)
			}
			maxDelay := float64(0)
			for _, port := range ports {
				for {
					code, _, err := exchange(ctx, fmt.Sprintf("http://127.0.0.1:%d", port), "/v1/models", "GET", key, nil)
					if err != nil {
						t.Fatal("replica unavailable during revocation")
					}
					delay := time.Since(started).Seconds()
					if code == 401 {
						if delay > maxDelay {
							maxDelay = delay
						}
						break
					}
					if delay > 5 {
						t.Fatalf("replica still accepts revoked key after %.3fs", delay)
					}
					time.Sleep(50 * time.Millisecond)
				}
			}
			r.Measured[fmt.Sprint("revocationSeconds/outage=", outage)] = maxDelay
			if maxDelay > 5 {
				t.Errorf("revocation observed after %.3fs, threshold 5s", maxDelay)
			}
		})
	}
}

func databaseReadProbe(port int, token string, timeout time.Duration) (int, error) {
	ctx, c := context.WithTimeout(context.Background(), timeout)
	defer c()
	req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/admin/v1/keys", port), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Tenant", "tenant-aicust1")
	response, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<20))
	return response.StatusCode, nil
}

func denyGatewayDatabase(t *testing.T) {
	t.Helper()
	d, err := dynamic.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	api := d.Resource(schema.GroupVersionResource{Group: "cilium.io", Version: "v2", Resource: "ciliumnetworkpolicies"}).Namespace("cozy-ai")
	name := fmt.Sprintf("e2e-db-outage-%d", time.Now().UnixNano())
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": map[string]any{"name": name}, "spec": map[string]any{"endpointSelector": map[string]any{"matchLabels": map[string]any{"app.kubernetes.io/name": "cozyai-gateway"}}, "egressDeny": []any{map[string]any{"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": "tenant-aiprov"}}}, "toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "5432", "protocol": "TCP"}}}}}}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err = api.Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if err := api.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Error("database connectivity restoration failed")
		}
	})
}

func modelIsolation(t *testing.T, r *result) {
	private := map[string]string{}
	for _, tenant := range []string{"tenant-aicust1", "tenant-aicust2"} {
		model, _ := clonedModel(t, r, tenant, false, "")
		approveModel(t, model, false)
		endpoint := modelEndpoint(t, model)
		endpointState(t, endpoint.api, endpoint.name, "Ready", 10*time.Minute)
		private[tenant] = model.name
	}
	for _, tenant := range []string{"tenant-aicust1", "tenant-aicust2"} {
		t.Run(tenant, func(t *testing.T) {
			key, _, _ := issueKey(t, tenant, nil, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()
			code, raw, err := tenantRequest(ctx, tenant, key, "GET", "/v1/models", nil)
			if err != nil || code != 200 {
				t.Fatal("model discovery failed")
			}
			var list struct{ Data []struct{ ID string } }
			if json.Unmarshal(raw, &list) != nil {
				t.Fatal("invalid models response")
			}
			seen := map[string]bool{}
			for _, m := range list.Data {
				seen[m.ID] = true
			}
			other := "tenant-aicust1"
			if tenant == other {
				other = "tenant-aicust2"
			}
			r.Measured[tenant+"/public"] = seen["e2e-qwen"]
			if !seen["e2e-qwen"] {
				t.Error("provider model missing")
			}
			if !seen[private[tenant]] {
				t.Error("own private model missing")
			}
			for _, model := range []string{"e2e-qwen", private[tenant]} {
				code, _, err := tenantRequest(ctx, tenant, key, "POST", "/v1/chat/completions", map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hello"}}, "max_tokens": 1})
				if err != nil || code != 200 {
					t.Fatalf("authorized model positive control HTTP %d", code)
				}
			}
			if seen[private[other]] {
				t.Error("foreign private model disclosed")
			}
			code, _, err = tenantRequest(ctx, tenant, key, "POST", "/v1/chat/completions", map[string]any{"model": private[other], "messages": []any{map[string]any{"role": "user", "content": "hello"}}})
			r.Measured[tenant+"/foreignStatus"] = code
			if err != nil || (code != 403 && code != 404) {
				t.Errorf("foreign model returned %d", code)
			}
			// A separate cross-plane network probe is mandatory, not inferred from API denial.
			networkIsolation(t, r, tenant)
		})
	}
}
func init() { drivers["A5"] = keyRevocation; drivers["A8"] = modelIsolation }

func errorCode(body []byte) string {
	var v struct{ Error struct{ Code string } }
	_ = json.Unmarshal(body, &v)
	return v.Error.Code
}
