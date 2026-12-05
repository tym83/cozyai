//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

func inferenceFixture(t *testing.T, label string, mutate func(map[string]any)) (dynamic.ResourceInterface, string) {
	return inferenceFixtureForTenant(t, "tenant-aiprov", label, mutate)
}

func inferenceFixtureForTenant(t *testing.T, tenant, label string, mutate func(map[string]any)) (dynamic.ResourceInterface, string) {
	t.Helper()
	api := resourceClient(t, managementConfig(t), "tenant-aiprov", "inferenceendpoints")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	original, err := api.Get(ctx, "e2e-qwen", metav1.GetOptions{})
	if err != nil {
		t.Fatal("GitOps model fixture unavailable")
	}
	name := fmt.Sprintf("e2e-%s-%d", label, time.Now().UnixNano())
	spec, _, _ := unstructured.NestedMap(original.Object, "spec")
	visibility := "public"
	if tenant != "tenant-aiprov" {
		visibility = "tenant"
	}
	spec["publish"] = map[string]any{"name": name, "visibility": visibility}
	spec["scaling"] = map[string]any{"minReplicas": int64(0), "maxReplicas": int64(1), "idleTimeout": "5s"}
	if mutate != nil {
		mutate(spec)
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "InferenceEndpoint", "metadata": map[string]any{"name": name, "namespace": tenant, "labels": map[string]any{"ai.aenix.io/e2e": label}}, "spec": spec}}
	api = resourceClient(t, managementConfig(t), tenant, "inferenceendpoints")
	if _, err = api.Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { (&crFixture{api: api, name: name, tenant: tenant, t: t}).remove() })
	return api, name
}

func endpointState(t *testing.T, api dynamic.ResourceInterface, name, state string, timeout time.Duration) {
	t.Helper()
	poll(t, "endpoint "+state, timeout, func() bool {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		obj, err := api.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		value, _, _ := unstructured.NestedString(obj.Object, "status", "state")
		if value == state && obj.GetNamespace() != "tenant-aiprov" {
			workloadTLS(t, obj.GetNamespace(), "ai.aenix.io/endpoint="+name)
		}
		return value == state
	})
}

func singleActivation(t *testing.T, r *result) {
	api, name := inferenceFixture(t, "a3", nil)
	endpointState(t, api, name, "Idle", 5*time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 26*time.Minute)
	defer cancel()
	current, err := api.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// REST request deadlines also terminate streaming response bodies. The
	// observer must cover the whole load Job, not the 20-second CRUD timeout.
	watchConfig := managementConfig(t)
	watchConfig.Timeout = 0
	watchAPI := resourceClient(t, watchConfig, "tenant-aiprov", "inferenceendpoints")
	watch, err := watchAPI.Watch(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + name, ResourceVersion: current.GetResourceVersion()})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Stop()
	var mu sync.Mutex
	transitions := []string{"Idle"}
	watchClosed := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-watch.ResultChan():
				if !ok {
					mu.Lock()
					watchClosed = ctx.Err() == nil
					mu.Unlock()
					return
				}
				obj, ok := event.Object.(*unstructured.Unstructured)
				if !ok {
					continue
				}
				state, _, _ := unstructured.NestedString(obj.Object, "status", "state")
				mu.Lock()
				if state != "" && state != transitions[len(transitions)-1] {
					transitions = append(transitions, state)
				}
				mu.Unlock()
			}
		}
	}()
	key, _, _ := issueKey(t, "tenant-aicust1", nil, map[string]any{"requestsPerMinute": 1000, "tokensPerMinute": 100000, "maxConcurrency": 50})
	result := loadJob(t, r, key, name, 50, 50, true)
	cancel()
	<-done
	mu.Lock()
	states := append([]string{}, transitions...)
	closed := watchClosed
	mu.Unlock()
	activations := 0
	for _, state := range states {
		if state == "Activating" {
			activations++
		}
	}
	r.Measured["activationTransitions"] = states
	r.Measured["activations"] = activations
	if closed || activations != 1 {
		t.Errorf("activation watch closed=%t; activations=%d, want 1", closed, activations)
	}
	for _, v := range result.Requests {
		if v.Seconds > 120 {
			t.Errorf("activation request took %.3fs, threshold 120s", v.Seconds)
		}
		if !(v.Status == 200 && v.Complete || v.Status == 503 && v.RetryAfter) {
			t.Errorf("activation request status=%d retryAfter=%t complete=%t", v.Status, v.RetryAfter, v.Complete)
		}
	}
	for _, quota := range []bool{false, true} {
		t.Run(fmt.Sprint("quota=", quota), func(t *testing.T) {
			if quota {
				zeroGPUQuota(t)
			}
			api, model := inferenceFixture(t, "a3-capacity", func(spec map[string]any) {
				delete(spec, "cpu")
				spec["gpu"] = map[string]any{"class": "h100-sim", "count": int64(8)}
			})
			endpointState(t, api, model, "Idle", 3*time.Minute)
			ctx, c := context.WithTimeout(context.Background(), 150*time.Second)
			defer c()
			code, body, err := tenantRequest(ctx, "tenant-aicust1", key, "POST", "/v1/chat/completions", map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hello"}}})
			want := 503
			wantCode := "no_capacity"
			if quota {
				want = 429
				wantCode = "quota_exceeded"
			}
			r.Measured[fmt.Sprint("capacityStatus/quota=", quota)] = code
			if err != nil || code != want || errorCode(body) != wantCode {
				t.Errorf("capacity HTTP %d code=%s want %d/%s", code, errorCode(body), want, wantCode)
			}
		})
	}
}

func zeroGPUQuota(t *testing.T) {
	t.Helper()
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	name := fmt.Sprintf("e2e-gpu-zero-%d", time.Now().UnixNano())
	quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceName("requests.nvidia.com/gpu"): resource.MustParse("0")}}}
	if _, err = k.CoreV1().ResourceQuotas("tenant-aiprov").Create(ctx, quota, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if err := k.CoreV1().ResourceQuotas("tenant-aiprov").Delete(c, name, metav1.DeleteOptions{}); err != nil {
			t.Error(err)
		}
	})
}

func canary(t *testing.T, r *result) {
	api, name := inferenceFixture(t, "a9", func(spec map[string]any) {
		spec["scaling"].(map[string]any)["minReplicas"] = int64(1)
		revisions := spec["revisions"].([]any)
		base := revisions[0].(map[string]any)
		model := base["model"]
		spec["revisions"] = []any{map[string]any{"name": "stable", "model": model, "weight": int64(90)}, map[string]any{"name": "canary", "model": model, "weight": int64(10)}}
	})
	// Traffic percentages and rollback failures must not include cold starts.
	poll(t, "both canary revisions ready", 10*time.Minute, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		obj, err := api.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		revisions, _, _ := unstructured.NestedSlice(obj.Object, "status", "revisions")
		if len(revisions) != 2 {
			return false
		}
		for _, raw := range revisions {
			revision, ok := raw.(map[string]any)
			if !ok {
				return false
			}
			n, _, _ := unstructured.NestedInt64(revision, "readyReplicas")
			if n < 1 {
				return false
			}
		}
		return true
	})
	key, id, _ := issueKey(t, "tenant-aicust1", nil, map[string]any{"requestsPerMinute": 10000, "tokensPerMinute": 1000000})
	loaded := loadJob(t, r, key, name, 1000, 10, false)
	for _, v := range loaded.Requests {
		if v.Status != 200 || !v.Complete {
			t.Errorf("canary request failed: %d", v.Status)
		}
	}
	db := usageDB(t)
	var total, count int
	poll(t, "1000 canary usage events", time.Minute, func() bool {
		err := db.QueryRow(context.Background(), "SELECT count(*), count(*) FILTER (WHERE revision='canary') FROM usage_events WHERE tenant=$1 AND key_id=$2", "tenant-aicust1", id).Scan(&total, &count)
		return err == nil && total >= 1000
	})
	share := float64(count) / float64(total)
	r.Measured["canaryRequests"] = count
	r.Measured["canaryShare"] = share
	if total != 1000 || share < 0.07 || share > 0.13 {
		t.Errorf("canary %d/%d outside 7..13%%", count, total)
	}
	// Keep requests active across the declarative rollback, then inspect their results.
	rollback := loadJob(t, r, key, name, 100, 5, false, func() {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		_, err := api.Patch(ctx, name, types.JSONPatchType, []byte(`[{"op":"replace","path":"/spec/revisions/0/weight","value":100},{"op":"replace","path":"/spec/revisions/1/weight","value":0}]`), metav1.PatchOptions{})
		if err != nil {
			t.Fatal(err)
		}
	})
	failures := 0
	for _, v := range rollback.Requests {
		if v.Status != 200 || !v.Complete {
			failures++
		}
	}
	r.Measured["rollbackFailures"] = failures
	if failures != 0 {
		t.Errorf("rollback lost %d requests", failures)
	}
}
func init() { drivers["A3"] = singleActivation; drivers["A9"] = canary }
