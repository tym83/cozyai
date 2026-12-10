//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

type slsFixture struct {
	t                                *testing.T
	tenant, name, id, key, namespace string
	api                              dynamic.ResourceInterface
	kube                             kubernetes.Interface
}

func serverlessFixture(t *testing.T, tenant, sdk string, stream bool, min, max int) *slsFixture {
	t.Helper()
	lock, err := os.ReadFile("fixtures/workers.lock.json")
	if err != nil {
		t.Fatal("SDK worker image lock missing")
	}
	images := map[string]string{}
	if json.Unmarshal(lock, &images) != nil || images[sdk] == "" {
		t.Fatal("SDK worker image not pinned")
	}
	name := fmt.Sprintf("e2e-sls-%d", time.Now().UnixNano())
	api := resourceClient(t, managementConfig(t), tenant, "serverlessendpoints")
	spec := map[string]any{"image": images[sdk], "cpu": map[string]any{"cpu": "250m", "memory": "512Mi"}, "scaling": map[string]any{"minWorkers": int64(min), "maxWorkers": int64(max), "jobsPerWorker": int64(1), "idleTimeout": "5s"}, "executionTimeout": "10m", "maxAttempts": int64(3)}
	if stream {
		spec["env"] = []any{map[string]any{"name": "STREAM", "value": "1"}}
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "ServerlessEndpoint", "metadata": map[string]any{"name": name, "namespace": tenant, "labels": map[string]any{"ai.aenix.io/e2e": "serverless"}}, "spec": spec}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err = api.Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if err := api.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Error("serverless fixture cleanup failed")
		}
	})
	f := &slsFixture{t: t, tenant: tenant, name: name, api: api}
	poll(t, "controller assigns ServerlessEndpoint ID and workload", 3*time.Minute, func() bool {
		c, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		obj, err := api.Get(c, name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		f.id, _, _ = unstructured.NestedString(obj.Object, "status", "endpointID")
		f.namespace, _, _ = unstructured.NestedString(obj.Object, "status", "workload", "namespace")
		return len(f.id) == 14 && f.namespace != ""
	})
	f.key, _, _ = issueKey(t, tenant, nil, map[string]any{"requestsPerMinute": 100000, "tokensPerMinute": 10000000})
	cluster := strings.TrimPrefix(tenant, "tenant-")
	if _, err := cp(cluster, nil, "get", "namespace", f.namespace, "-o", "name"); err != nil {
		t.Fatal("workload namespace unavailable")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", filepath.Join("..", "..", "stand", ".state", tenant+"-computeplane.kubeconfig"))
	if err != nil {
		t.Fatal("workload config unavailable")
	}
	cfg.Timeout = 20 * time.Second
	f.kube, err = kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *slsFixture) call(t *testing.T, method, path string, body any) map[string]any {
	t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 150*time.Second)
	defer c()
	code, raw, err := tenantRequest(ctx, f.tenant, f.key, method, "/v2/"+f.id+path, body)
	if err != nil || code != 200 {
		t.Fatalf("serverless %s HTTP %d (body redacted)", path, code)
	}
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil {
		t.Fatal("invalid serverless JSON")
	}
	return v
}

func (f *slsFixture) submit(t *testing.T, input map[string]any, extra map[string]any) string {
	t.Helper()
	body := map[string]any{"input": input}
	for k, v := range extra {
		body[k] = v
	}
	v := f.call(t, "POST", "/run", body)
	id, _ := v["id"].(string)
	if id == "" {
		t.Fatal("job id missing")
	}
	return id
}

func (f *slsFixture) state(t *testing.T, id, state string, timeout time.Duration) map[string]any {
	t.Helper()
	var v map[string]any
	poll(t, "job "+state, timeout, func() bool {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		code, raw, err := tenantRequest(ctx, f.tenant, f.key, "GET", "/v2/"+f.id+"/status/"+id, nil)
		if err != nil || code >= 500 {
			return false
		}
		if code != 200 {
			t.Fatalf("status HTTP %d", code)
		}
		if json.Unmarshal(raw, &v) != nil {
			t.Fatal("invalid status JSON")
		}
		return v["status"] == state
	})
	return v
}

func (f *slsFixture) pods(t *testing.T) []corev1.Pod {
	t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
	defer c()
	pods, err := f.kube.CoreV1().Pods(f.namespace).List(ctx, metav1.ListOptions{LabelSelector: "ai.aenix.io/endpoint=" + f.name})
	if err != nil {
		t.Fatal("cannot list worker pods")
	}
	return pods.Items
}

func runSDKMatrix(t *testing.T, r *result) {
	for _, sdk := range []string{"2.2.1", "2.3.0", "2.4.1"} {
		t.Run(sdk, func(t *testing.T) {
			echo := serverlessFixture(t, "tenant-aicust1", sdk, false, 0, 1)
			id := echo.submit(t, map[string]any{"echo": sdk}, nil)
			job := echo.state(t, id, "COMPLETED", 3*time.Minute)
			output, _ := job["output"].(map[string]any)
			if output["echo"] != sdk {
				t.Error("RunPod output changed")
			}
			sync := echo.call(t, "POST", "/runsync?wait=90000", map[string]any{"input": map[string]any{"echo": sdk}})
			output, _ = sync["output"].(map[string]any)
			if sync["status"] != "COMPLETED" || output["echo"] != sdk {
				t.Error("runsync output mismatch")
			}
			streaming := serverlessFixture(t, "tenant-aicust1", sdk, true, 0, 1)
			id = streaming.submit(t, map[string]any{"count": 3}, nil)
			streaming.state(t, id, "COMPLETED", 3*time.Minute)
			v := streaming.call(t, "GET", "/stream/"+id, nil)
			chunks, _ := v["stream"].([]any)
			if len(chunks) != 3 {
				t.Fatalf("SDK %s returned %d chunks", sdk, len(chunks))
			}
			for i, chunk := range chunks {
				item, _ := chunk.(map[string]any)
				output, _ := item["output"].(map[string]any)
				if output["n"] != float64(i) {
					t.Error("stream chunk changed or reordered")
				}
			}
			r.Measured[sdk] = map[string]any{"async": "COMPLETED", "sync": "COMPLETED", "streamChunks": len(chunks)}
		})
	}
}
func init() { drivers["B1"] = runSDKMatrix }
