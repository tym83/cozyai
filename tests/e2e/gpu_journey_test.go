//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func gpuJourney(t *testing.T, r *result) {
	// Customer tenant creation belongs to stand/up.sh in tenant-root. This
	// journey registers its actual customer identity in the pre-created tenant.
	identity := realIdentity(t, "tenant-aicust1", "tenant-admin")
	if identity.BearerToken == "" {
		t.Fatal("customer registration token missing")
	}
	r.Measured["customer"] = "tenant-aicust1"
	_, token := prepaidFixture(t, "tenant-aicust1")
	topUp(t, token, "tenant-aicust1", "100")
	volume := createCR(t, "tenant-aicust1", "networkvolumes", "NetworkVolume", map[string]any{"size": "1Gi"})
	start := time.Now().UTC()
	pod := notebookFixture(t, r, volume.name)
	pod.exec("sh", "-ec", "printf journey-volume >/workspace/journey-marker; sync")
	original := pod.get()
	namespace, _, _ := unstructured.NestedString(original.Object, "status", "workload", "namespace")
	name, _, _ := unstructured.NestedString(original.Object, "status", "podName")
	pod.patch(map[string]any{"suspended": true})
	pod.phase("Stopped")
	volume.phase("Bound")
	db := usageDB(t)
	var interval string
	var end time.Time
	var billed string
	poll(t, "journey GPU charge settled", 2*time.Minute, func() bool {
		return db.QueryRow(context.Background(), `SELECT id,end_at,charged_amount::text FROM usage_intervals WHERE tenant=$1 AND namespace=$2 AND object_name=$3 AND product='gpu-pod' AND end_at IS NOT NULL AND charged_until=end_at ORDER BY end_at DESC LIMIT 1`, pod.tenant, namespace, name).Scan(&interval, &end, &billed) == nil
	})
	query := url.Values{"tenant": {pod.tenant}, "from": {start.Format(time.RFC3339Nano)}, "to": {end.Format(time.RFC3339Nano)}}
	raw := billingCall(t, token, "GET", "/v1/usage/report?"+query.Encode(), nil)
	var report billingReport
	if json.Unmarshal(raw, &report) != nil {
		t.Fatal("journey usage report invalid")
	}
	var reported string
	for _, line := range report.Lines {
		if line.ID == interval {
			reported = line.Pricing.Amount
		}
	}
	if reported == "" {
		t.Fatal("journey GPU interval missing from bill")
	}
	var invoice string
	if err := db.QueryRow(context.Background(), `SELECT coalesce(-sum(amount),0)::text FROM balance_updates WHERE tenant=$1 AND reference=$2 AND kind='charge'`, pod.tenant, interval).Scan(&invoice); err != nil {
		t.Fatal(err)
	}
	if decimal(t, reported).FloatString(2) != decimal(t, invoice).FloatString(2) || decimal(t, billed).Cmp(decimal(t, invoice)) != 0 {
		t.Error("usage report differs from actual billing debit")
	}
	pod.patch(map[string]any{"suspended": false})
	pod.phase("Running")
	if string(pod.exec("cat", "/workspace/journey-marker")) != "journey-volume" {
		t.Error("journey volume lost across stop/start")
	}
	pod.patch(map[string]any{"suspended": true})
	pod.phase("Stopped")
	r.Measured["reportedGPUCharge"] = reported
	r.Measured["billedGPUCharge"] = invoice
	r.Measured["differenceAtCentPrecision"] = decimal(t, reported).Sub(decimal(t, reported), decimal(t, invoice)).FloatString(2)
	r.Measured["volumeRetained"] = true
	r.Status = "partial"
	r.Reason = "Existing customer and ledger settlement verified; provider registration and external invoice source unavailable"
}
func init() { drivers["J1"] = gpuJourney }
