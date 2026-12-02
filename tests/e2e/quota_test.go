//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

func gpuQuota(t *testing.T, r *result) {
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	cm, err := k.CoreV1().ConfigMaps("cozy-ai").Get(ctx, "tenant-aicust1", metav1.GetOptions{})
	if err != nil {
		t.Fatal("bootstrap enrollment unavailable")
	}
	original := cm.Data["config.json"]
	t.Cleanup(func() {
		raw, _ := json.Marshal(map[string]any{"data": map[string]string{"config.json": original}})
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if _, err := k.CoreV1().ConfigMaps("cozy-ai").Patch(ctx, cm.Name, types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
			t.Error("GPU budget restoration failed")
		}
	})
	var config map[string]any
	if json.Unmarshal([]byte(original), &config) != nil {
		t.Fatal("invalid bootstrap configuration")
	}
	for _, limit := range []int64{2, 1} {
		config["budgets"] = []any{map[string]any{"class": "h100-sim", "nominal": limit, "hard": limit}}
		data, _ := json.Marshal(config)
		patch, _ := json.Marshal(map[string]any{"data": map[string]string{"config.json": string(data)}})
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = k.CoreV1().ConfigMaps("cozy-ai").Patch(ctx, cm.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		c()
		if err != nil {
			t.Fatal(err)
		}
		poll(t, "queue and hard GPU quota converge", 2*time.Minute, func() bool {
			raw, err := cp("aicust1", nil, "-n", "tenant-aicust1", "get", "resourcequota", "cozyai-gpu", "-o", "json")
			if err != nil {
				return false
			}
			var quota corev1.ResourceQuota
			if json.Unmarshal(raw, &quota) != nil {
				return false
			}
			hard := quota.Spec.Hard["requests.nvidia.com/gpu"]
			if hard.Value() != limit {
				return false
			}
			raw, err = cp("aicust1", nil, "get", "clusterqueue", "cozyai-tenant-aicust1", "-o", "json")
			if err != nil {
				return false
			}
			var queue unstructured.Unstructured
			if json.Unmarshal(raw, &queue.Object) != nil {
				return false
			}
			groups, _, _ := unstructured.NestedSlice(queue.Object, "spec", "resourceGroups")
			for _, g := range groups {
				group, _ := g.(map[string]any)
				flavors, _ := group["flavors"].([]any)
				for _, f := range flavors {
					flavor, _ := f.(map[string]any)
					resources, _ := flavor["resources"].([]any)
					for _, r := range resources {
						resource, _ := r.(map[string]any)
						if resource["name"] == "nvidia.com/gpu" {
							switch value := resource["nominalQuota"].(type) {
							case float64:
								return value == float64(limit)
							case string:
								return value == map[int64]string{1: "1", 2: "2"}[limit]
							}
						}
					}
				}
			}
			return false
		})
	}
	excess := gpuFixture(t, "tenant-aicust1", "")
	excess.patch(map[string]any{"gpu": map[string]any{"class": "h100-sim", "count": int64(2)}})
	poll(t, "excess request has quota reason", 2*time.Minute, func() bool {
		obj := excess.get()
		reason, _, _ := unstructured.NestedString(obj.Object, "status", "reason")
		r.Measured["excessReason"] = reason
		phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
		if phase == "Running" {
			t.Fatal("GPU request exceeded the single source budget")
		}
		return reason == "QuotaExceeded" || reason == "quota_exceeded"
	})
	r.Measured["projectedBudgets"] = []int{2, 1}
	r.Measured["excessGPURequest"] = 2
}
func init() { drivers["D6"] = gpuQuota }
