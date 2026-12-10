//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

func setBalance(t *testing.T, token, tenant, target string) {
	t.Helper()
	current, ok := new(big.Rat).SetString(billingBalance(t, token, tenant))
	if !ok {
		t.Fatal("invalid current balance")
	}
	wanted, ok := new(big.Rat).SetString(target)
	if !ok {
		t.Fatal("invalid target balance")
	}
	difference := new(big.Rat).Sub(wanted, current)
	if difference.Sign() == 0 {
		return
	}
	billingCall(t, token, "POST", "/v1/billing/balance-updates", map[string]any{"idempotencyKey": fmt.Sprintf("e2e-adjust-%d", time.Now().UnixNano()), "tenant": tenant, "kind": "adjustment", "amount": difference.FloatString(9), "currency": "USD", "source": "e2e-acceptance"})
}

func prepaidFixture(t *testing.T, tenant string) (*crFixture, string) {
	t.Helper()
	token := billingToken(t)
	originalBalance := billingBalance(t, token, tenant)
	t.Cleanup(func() { setBalance(t, token, tenant, originalBalance) })
	series := fmt.Sprintf("e2e-%d", time.Now().UnixNano())
	effective := time.Now().Add(20 * time.Second)
	createCR(t, "", "ratecards", "RateCard", map[string]any{"series": series, "effectiveFrom": effective.UTC().Format(time.RFC3339), "currency": "USD", "gpu": map[string]any{"h100-sim": map[string]any{"onDemandPerSecond": "0.1", "warmNodePerSecond": "0.00001", "interruptiblePerSecond": "0.05"}}, "cpu": map[string]any{"vcpuPerSecond": "0.001", "memoryGiBPerSecond": "0.0001"}, "storage": map[string]any{"replicated": map[string]any{"perGiBHour": "0.001"}, "local": map[string]any{"perGiBHour": "0.001"}, "": map[string]any{"perGiBHour": "0.001"}}, "sandbox": map[string]any{"activePerSecond": "0.001", "warmPerSecond": "0.0001"}, "tokens": map[string]any{"e2e-qwen": map[string]any{"inputPerMillion": "1", "outputPerMillion": "2"}}})
	api := resourceClient(t, managementConfig(t), tenant, "usagepolicies")
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	original, err := api.Get(ctx, "default", metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	desired := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "UsagePolicy", "metadata": map[string]any{"name": "default", "namespace": tenant, "annotations": map[string]any{"ai.aenix.io/rate-card-series": series}}, "spec": map[string]any{"currency": "USD", "prepaid": true, "minStartBalance": map[string]any{"amount": "1"}, "hysteresis": "1"}}}
	if original == nil {
		_, err = api.Create(ctx, desired, metav1.CreateOptions{})
	} else {
		desired.SetResourceVersion(original.GetResourceVersion())
		_, err = api.Update(ctx, desired, metav1.UpdateOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if original == nil {
			if err := api.Delete(ctx, "default", metav1.DeleteOptions{}); err != nil {
				t.Error("test policy cleanup failed")
			}
		} else {
			current, err := api.Get(ctx, "default", metav1.GetOptions{})
			if err != nil {
				t.Error(err)
				return
			}
			original.SetResourceVersion(current.GetResourceVersion())
			if _, err = api.Update(ctx, original, metav1.UpdateOptions{}); err != nil {
				t.Error("original policy restoration failed")
			}
		}
	})
	for time.Now().Before(effective) {
		time.Sleep(time.Second)
	}
	return &crFixture{api: api, name: "default", tenant: tenant, t: t}, token
}

func prepayment(t *testing.T, r *result) {
	tenant := "tenant-aicust1"
	policy, token := prepaidFixture(t, tenant)
	setBalance(t, token, tenant, "0.5")
	volume := createCR(t, tenant, "networkvolumes", "NetworkVolume", map[string]any{"size": "1Gi"})
	f := gpuFixture(t, tenant, volume.name)
	poll(t, "below-minimum admission denied", time.Minute, func() bool {
		obj := f.get()
		phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
		if phase == "Running" {
			t.Fatal("workload started below minimum balance")
		}
		raw, _ := json.Marshal(obj.Object["status"])
		return strings.Contains(string(raw), "MinStartBalance")
	})
	setBalance(t, token, tenant, "2")
	f.phase("Running")
	volume.phase("Bound")
	var zeroAt time.Time
	poll(t, "prepaid balance reaches zero", 3*time.Minute, func() bool {
		amount, ok := new(big.Rat).SetString(billingBalance(t, token, tenant))
		if !ok {
			t.Fatal("invalid balance")
		}
		if amount.Sign() <= 0 {
			zeroAt = time.Now()
			return true
		}
		return false
	})
	poll(t, "workload stopped within 60 seconds", 60*time.Second, func() bool {
		state, _, _ := unstructured.NestedString(f.get().Object, "status", "phase")
		return state == "Stopped"
	})
	latency := time.Since(zeroAt)
	r.Measured["zeroToStopSeconds"] = latency.Seconds()
	if latency > 60*time.Second {
		t.Error("prepaid stop exceeded 60 seconds")
	}
	for _, balance := range []string{"0.2", "0.8", "0.3", "0.9"} {
		setBalance(t, token, tenant, balance)
		time.Sleep(12 * time.Second)
		state, _, _ := unstructured.NestedString(policy.get().Object, "status", "state")
		phase, _, _ := unstructured.NestedString(f.get().Object, "status", "phase")
		if state != "Suspended" || phase != "Stopped" {
			t.Error("balance within hysteresis resumed workload")
		}
	}
	db := usageDB(t)
	claim, _, _ := unstructured.NestedString(volume.get().Object, "status", "claimName")
	var activeStorage int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM usage_intervals WHERE tenant=$1 AND product='volume' AND object_name=$2 AND end_at IS NULL AND checkpoint_at>$3`, tenant, claim, zeroAt).Scan(&activeStorage); err != nil || activeStorage == 0 {
		t.Error("storage accounting stopped with GPU")
	}
	r.Measured["activeStorageIntervals"] = activeStorage
	r.Measured["hysteresisFlaps"] = 0
	setBalance(t, token, tenant, "3")
	f.phase("Running")
}

func policyThreshold(t *testing.T, p *crFixture, suspend bool) {
	t.Helper()
	var thresholds any = []any{}
	if suspend {
		thresholds = []any{map[string]any{"name": "e2e-suspend", "balanceBelow": "1000000", "action": "suspend"}}
	}
	raw, _ := json.Marshal(map[string]any{"spec": map[string]any{"thresholds": thresholds}})
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	if _, err := p.api.Patch(ctx, p.name, types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
}
func init() { drivers["D4"] = prepayment }
