//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func virtualMachineFixture(t *testing.T) string {
	t.Helper()
	_ = execTarget(t, "tenant-aicust1")
	name := fmt.Sprintf("e2e-vm-%d", time.Now().UnixNano())
	// Exercise the workload KubeVirt API, never create a customer VM on a
	// management node as a fallback when the workload runtime is unavailable.
	manifest := map[string]any{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine", "metadata": map[string]any{"name": name, "namespace": "cozyai-e2e"}, "spec": map[string]any{"runStrategy": "Always", "template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"ai.aenix.io/managed": "true", "ai.aenix.io/billable": "true", "ai.aenix.io/tenant": "tenant-aicust1", "ai.aenix.io/gpu-class": "h100-sim", "ai.aenix.io/product": "vm"}}, "spec": map[string]any{"domain": map[string]any{"resources": map[string]any{"requests": map[string]any{"memory": "512Mi"}}, "devices": map[string]any{"disks": []any{map[string]any{"name": "root", "disk": map[string]any{"bus": "virtio"}}}, "gpus": []any{map[string]any{"name": "gpu", "deviceName": "nvidia.com/gpu"}}}}, "volumes": []any{map[string]any{"name": "root", "containerDisk": map[string]any{"image": "quay.io/kubevirt/cirros-container-disk-demo:latest"}}}}}}}
	raw, _ := json.Marshal(manifest)
	if _, err := cp("aicust1", raw, "apply", "--validate=false", "-f", "-"); err != nil {
		t.Fatal("workload KubeVirt GPU VM API is unavailable")
	}
	t.Cleanup(func() {
		if _, err := cp("aicust1", nil, "-n", "cozyai-e2e", "delete", "virtualmachine", name, "--ignore-not-found", "--wait=false"); err != nil {
			t.Error("VM cleanup failed")
		}
	})
	poll(t, "GPU VM running", 5*time.Minute, func() bool {
		raw, err := cp("aicust1", nil, "-n", "cozyai-e2e", "get", "vmi", name, "-o", "json")
		if err != nil {
			return false
		}
		var v struct{ Status struct{ Phase string } }
		return json.Unmarshal(raw, &v) == nil && v.Status.Phase == "Running"
	})
	return name
}

func intervalLifecycle(t *testing.T, r *result, product string, start time.Time, stop func()) {
	t.Helper()
	db := usageDB(t)
	type observation struct {
		ID                string
		Sequence          int64
		Start, Checkpoint time.Time
		End               *time.Time
	}
	var live []observation
	read := func() []observation {
		rows, err := db.Query(context.Background(), `SELECT id,sequence,start_at,checkpoint_at,end_at FROM usage_intervals WHERE tenant=$1 AND product=$2 AND start_at>=$3 ORDER BY id`, "tenant-aicust1", product, start)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := []observation{}
		for rows.Next() {
			var v observation
			if err := rows.Scan(&v.ID, &v.Sequence, &v.Start, &v.Checkpoint, &v.End); err != nil {
				t.Fatal(err)
			}
			out = append(out, v)
		}
		if rows.Err() != nil {
			t.Fatal(rows.Err())
		}
		return out
	}
	poll(t, product+" open checkpoint", 3*time.Minute, func() bool {
		live = read()
		if len(live) == 0 {
			return false
		}
		for _, v := range live {
			if v.End == nil && v.Checkpoint.Sub(v.Start) >= time.Minute {
				return true
			}
		}
		return false
	})
	stop()
	var closed []observation
	poll(t, product+" closed interval", 3*time.Minute, func() bool {
		closed = read()
		if len(closed) == 0 {
			return false
		}
		for _, v := range closed {
			if v.End == nil {
				return false
			}
		}
		return true
	})
	ids := map[string]bool{}
	for _, v := range closed {
		if ids[v.ID] {
			t.Error("duplicate interval identity")
		}
		ids[v.ID] = true
		if v.End.Before(v.Start) || v.Checkpoint.Before(v.Start) || v.Sequence < 1 {
			t.Error("interval ordering violated")
		}
	}
	r.Measured[product] = closed
}

func intervalProducts(t *testing.T, r *result) {
	t.Run("gpu-pod", func(t *testing.T) {
		start := time.Now()
		f := gpuFixture(t, "tenant-aicust1", "")
		f.phase("Running")
		intervalLifecycle(t, r, "gpu-pod", start, func() { f.patch(map[string]any{"suspended": true}); f.phase("Stopped") })
	})
	t.Run("serverless-worker", func(t *testing.T) {
		start := time.Now()
		f := serverlessFixture(t, "tenant-aicust1", "2.4.1", false, 1, 1)
		poll(t, "warm handler running", 3*time.Minute, func() bool { return len(f.pods(t)) == 1 })
		intervalLifecycle(t, r, "serverless-worker", start, func() {
			(&crFixture{api: f.api, name: f.name, tenant: f.tenant, t: t}).patch(map[string]any{"suspended": true})
			poll(t, "worker stopped", 3*time.Minute, func() bool { return len(f.pods(t)) == 0 })
		})
	})
	t.Run("sandbox", func(t *testing.T) {
		start := time.Now()
		f := sandboxFixture(t, 1)
		sandboxWarm(t, f, 1)
		key, _, _ := issueKey(t, f.tenant, nil, nil)
		session := claimSandbox(t, f, key)
		session.ready(t)
		intervalLifecycle(t, r, "sandbox", start, func() {
			ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
			defer c()
			code, _, err := tenantRequest(ctx, session.tenant, session.token, "DELETE", session.path, nil)
			if err != nil || code != 204 {
				t.Fatal("sandbox stop failed")
			}
		})
	})
	t.Run("vm", func(t *testing.T) {
		start := time.Now()
		name := virtualMachineFixture(t)
		intervalLifecycle(t, r, "vm", start, func() {
			if _, err := cp("aicust1", nil, "-n", "cozyai-e2e", "patch", "virtualmachine", name, "--type=merge", "-p", `{"spec":{"runStrategy":"Halted"}}`); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("warm-node", func(t *testing.T) {
		start := time.Now()
		_, node := disposableNode(t)
		cfg := execTarget(t, "tenant-aicust1")
		k, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		live, err := k.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if live.Labels == nil {
			live.Labels = map[string]string{}
		}
		live.Labels["ai.aenix.io/warm"] = "true"
		live.Labels["ai.aenix.io/tenant"] = "tenant-aicust1"
		live.Labels["ai.aenix.io/gpu-class"] = "h100-sim"
		if _, err = k.CoreV1().Nodes().Update(ctx, live, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		intervalLifecycle(t, r, "warm-node", start, func() {
			if _, err := cp("aicust1", nil, "label", "node", node.Name, "ai.aenix.io/warm=false", "--overwrite"); err != nil {
				t.Fatal(err)
			}
		})
	})
}
func init() { drivers["D1"] = intervalProducts }
