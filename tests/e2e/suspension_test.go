//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func suspendResume(t *testing.T, r *result) {
	for _, product := range []string{"gpu-pod", "serverless-worker", "sandbox", "inference-endpoint", "vm"} {
		t.Run(product, func(t *testing.T) {
			policy, token := prepaidFixture(t, "tenant-aicust1")
			setBalance(t, token, "tenant-aicust1", "100")
			poll(t, "initial admission open", time.Minute, func() bool {
				state, _, _ := unstructured.NestedString(policy.get().Object, "status", "state")
				return state == "OK"
			})
			key, _, _ := issueKey(t, "tenant-aicust1", nil, nil)
			var object *crFixture
			var stopped, resumed func() bool
			var retained func()
			var admissionPath string
			var admissionBody any
			switch product {
			case "gpu-pod":
				volume := createCR(t, "tenant-aicust1", "networkvolumes", "NetworkVolume", map[string]any{"size": "1Gi"})
				object = gpuFixture(t, "tenant-aicust1", volume.name)
				object.phase("Running")
				object.exec("sh", "-ec", "echo retained >/workspace/suspend-marker")
				stopped = func() bool {
					phase, _, _ := unstructured.NestedString(object.get().Object, "status", "phase")
					return phase == "Stopped"
				}
				resumed = func() bool {
					phase, _, _ := unstructured.NestedString(object.get().Object, "status", "phase")
					return phase == "Running"
				}
				retained = func() {
					if string(object.exec("cat", "/workspace/suspend-marker")) != "retained\n" {
						t.Error("suspension lost NetworkVolume")
					}
				}
			case "serverless-worker":
				f := serverlessFixture(t, "tenant-aicust1", "2.4.1", false, 1, 1)
				object = &crFixture{api: f.api, name: f.name, tenant: f.tenant, t: t}
				busy := f.submit(t, map[string]any{"sleep": 30}, nil)
				f.state(t, busy, "IN_PROGRESS", time.Minute)
				queued := f.submit(t, map[string]any{"echo": "queue-retained"}, map[string]any{"lowPriority": true})
				stopped = func() bool { return len(f.pods(t)) == 0 }
				resumed = func() bool { return len(f.pods(t)) > 0 }
				retained = func() {
					v := f.state(t, queued, "COMPLETED", 3*time.Minute)
					out, _ := v["output"].(map[string]any)
					if out["echo"] != "queue-retained" {
						t.Error("queue contents changed")
					}
				}
				admissionPath = "/v2/" + f.id + "/run"
				admissionBody = map[string]any{"input": map[string]any{"echo": "must-be-rejected"}}
			case "sandbox":
				object = sandboxFixture(t, 1)
				sandboxWarm(t, object, 1)
				session := claimSandbox(t, object, key)
				session.ready(t)
				stopped = func() bool {
					ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
					defer c()
					code, _, err := tenantRequest(ctx, session.tenant, session.token, "GET", session.path, nil)
					return err == nil && (code == 404 || code == 410 || code == 401)
				}
				resumed = func() bool {
					state, _, _ := unstructured.NestedString(policy.get().Object, "status", "state")
					return state == "OK"
				}
				retained = func() {
					ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
					defer c()
					code, _, err := tenantRequest(ctx, session.tenant, session.token, "GET", session.path, nil)
					if err != nil || (code != 404 && code != 410 && code != 401) {
						t.Error("suspended sandbox resurrected")
					}
				}
				admissionPath = "/v1/sandboxes"
				admissionBody = map[string]any{"pool": object.name}
			case "inference-endpoint":
				model, _ := clonedModel(t, r, "tenant-aicust1", false, "")
				approveModel(t, model, false)
				object = modelEndpoint(t, model)
				endpointState(t, object.api, object.name, "Ready", 10*time.Minute)
				stopped = func() bool {
					obj := object.get()
					replicas, _, _ := unstructured.NestedInt64(obj.Object, "status", "replicas")
					reason, _, _ := unstructured.NestedString(obj.Object, "status", "reason")
					return replicas == 0 && (reason == "Suspended" || obj.GetAnnotations()["ai.aenix.io/usage-suspended"] != "")
				}
				resumed = func() bool { return object.get().GetAnnotations()["ai.aenix.io/usage-suspended"] == "" }
				retained = func() {
					ctx, c := context.WithTimeout(context.Background(), 150*time.Second)
					defer c()
					code, _, err := tenantRequest(ctx, "tenant-aicust1", key, "POST", "/v1/chat/completions", map[string]any{"model": model.name, "messages": []any{map[string]any{"role": "user", "content": "Hello"}}, "max_tokens": 1})
					if err != nil || code != 200 {
						t.Error("endpoint did not reactivate on first request")
					}
				}
			case "vm":
				name := virtualMachineFixture(t)
				stopped = func() bool {
					raw, err := cp("aicust1", nil, "-n", "cozyai-e2e", "get", "vmi", name, "--ignore-not-found", "-o", "json")
					return err == nil && len(raw) == 0
				}
				resumed = func() bool {
					raw, err := cp("aicust1", nil, "-n", "cozyai-e2e", "get", "vmi", name, "-o", "json")
					var v struct{ Status struct{ Phase string } }
					return err == nil && json.Unmarshal(raw, &v) == nil && v.Status.Phase == "Running"
				}
				retained = func() {}
			}
			if admissionPath == "" {
				admissionPath = "/v1/chat/completions"
				admissionBody = map[string]any{"model": "e2e-qwen", "messages": []any{map[string]any{"role": "user", "content": "Hello"}}, "max_tokens": 1}
			}
			policyThreshold(t, policy, true)
			db := usageDB(t)
			var closedAt time.Time
			poll(t, "admission closes before workloads stop", time.Minute, func() bool {
				var state string
				if err := db.QueryRow(context.Background(), `SELECT state FROM tenant_usage_state WHERE tenant=$1`, "tenant-aicust1").Scan(&state); err != nil {
					t.Fatal(err)
				}
				if state != "Suspended" {
					if stopped() {
						t.Error("workload stopped before admission closed")
					}
					return false
				}
				closedAt = time.Now()
				return true
			})
			ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
			code, _, err := tenantRequest(ctx, "tenant-aicust1", key, "POST", admissionPath, admissionBody)
			c()
			if err != nil || (code != 402 && code != 409 && code != 403) {
				t.Errorf("suspended admission HTTP %d", code)
			}
			poll(t, "product suspension completes", 2*time.Minute, stopped)
			stoppedAt := time.Now()
			policyThreshold(t, policy, false)
			poll(t, "resume removes stop projection before reopening admission", 2*time.Minute, func() bool {
				var state string
				if err := db.QueryRow(context.Background(), `SELECT state FROM tenant_usage_state WHERE tenant=$1`, "tenant-aicust1").Scan(&state); err != nil {
					t.Fatal(err)
				}
				if state == "OK" && object != nil && object.get().GetAnnotations()["ai.aenix.io/usage-suspended"] != "" {
					t.Error("admission reopened before stop annotation was removed")
				}
				return state == "OK" && resumed()
			})
			retained()
			r.Measured[product] = map[string]any{"admissionClosedAt": closedAt, "stoppedAt": stoppedAt, "resumedAt": time.Now(), "suspendedAdmissionHTTP": code}
		})
	}
}
func init() { drivers["D5"] = suspendResume }
