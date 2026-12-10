//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

func noDoubleBilling(t *testing.T, r *result) {
	d, err := dynamic.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	api := d.Resource(schema.GroupVersionResource{Group: "billing.aenix.io", Version: "v1alpha1", Resource: "usagereports"}).Namespace("tenant-aicust1")
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	reports, err := api.List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal("hourly billing UsageReport API unavailable; double-billing assertion cannot run")
	}
	if len(reports.Items) == 0 {
		t.Fatal("no hourly UsageReports to compare")
	}
	db := usageDB(t)
	rows, err := db.Query(context.Background(), `SELECT DISTINCT object_uid FROM usage_intervals WHERE tenant=$1 AND gpu_count>0 AND billable AND object_uid<>''`, "tenant-aicust1")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	gpu := map[string]bool{}
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			t.Fatal(err)
		}
		gpu[uid] = true
	}
	if rows.Err() != nil || len(gpu) == 0 {
		t.Fatal("no second-based GPU interval identities")
	}
	duplicates := map[string]bool{}
	hourlyIDs := map[string]bool{}
	var walk func(any)
	walk = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			for k, x := range v {
				if k == "resourceId" || k == "objectUID" || k == "workload" {
					if id, ok := x.(string); ok {
						hourlyIDs[id] = true
						if gpu[id] {
							duplicates[id] = true
						}
					}
				}
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	for _, report := range reports.Items {
		walk(report.Object)
	}
	if len(hourlyIDs) == 0 {
		t.Fatal("hourly report has no resource identities; cannot prove absence")
	}
	r.Measured["secondBasedGPUIDs"] = len(gpu)
	r.Measured["hourlyResourceIDs"] = len(hourlyIDs)
	r.Measured["intersection"] = duplicates
	if len(duplicates) != 0 {
		t.Error("GPU resources included in both billing paths")
	}
}

type billingReport struct {
	Total, Currency string
	Lines           []struct {
		ID, Product string
		Pricing     struct{ Amount, Currency string }
	}
}

func decimal(t *testing.T, s string) *big.Rat {
	t.Helper()
	v, ok := new(big.Rat).SetString(s)
	if !ok {
		t.Fatal("invalid monetary amount")
	}
	return v
}

func exportParity(t *testing.T, r *result) {
	token := billingToken(t)
	tenant := "tenant-aicust1"
	db := usageDB(t)
	var start, end time.Time
	if err := db.QueryRow(context.Background(), `SELECT min(start_at),max(end_at) FROM usage_intervals WHERE tenant=$1 AND end_at IS NOT NULL AND end_at<now()-interval '1 minute'`, tenant).Scan(&start, &end); err != nil || !end.After(start) {
		t.Fatal("closed measured interval period unavailable")
	}
	query := url.Values{"tenant": {tenant}, "from": {start.UTC().Format(time.RFC3339Nano)}, "to": {end.UTC().Format(time.RFC3339Nano)}}
	path := "/v1/usage/report?" + query.Encode()
	raw := billingCall(t, token, "POST", path, nil)
	var report billingReport
	if json.Unmarshal(raw, &report) != nil || len(report.Lines) == 0 {
		t.Fatal("closed report is empty")
	}
	expected := decimal(t, report.Total)
	lines := map[string]*big.Rat{}
	for _, line := range report.Lines {
		lines[line.ID] = decimal(t, line.Pricing.Amount)
	}
	var aep []struct {
		ResourceID string
		Cost       json.Number
	}
	raw = billingCall(t, token, "GET", path+"&format=aep", nil)
	if json.Unmarshal(raw, &aep) != nil {
		t.Fatal("invalid AEP cost feed")
	}
	aepTotal := new(big.Rat)
	for _, row := range aep {
		aepTotal.Add(aepTotal, decimal(t, row.Cost.String()))
	}
	var hourly struct {
		Report struct {
			Consumers []struct {
				Workload     string
				Consumptions []struct{ Quantity json.Number }
			}
		}
	}
	raw = billingCall(t, token, "GET", path+"&format=usagereport", nil)
	if json.Unmarshal(raw, &hourly) != nil {
		t.Fatal("invalid UsageReport export")
	}
	hourlyTotal := new(big.Rat)
	for _, consumer := range hourly.Report.Consumers {
		for _, cost := range consumer.Consumptions {
			hourlyTotal.Add(hourlyTotal, decimal(t, cost.Quantity.String()))
		}
	}
	if expected.Cmp(aepTotal) != 0 || expected.Cmp(hourlyTotal) != 0 {
		t.Error("report/AEP-feed/UsageReport totals differ")
	}
	consumer := fmt.Sprintf("e2e-%d", time.Now().UnixNano())
	seen := map[string]bool{}
	exported := map[string]*big.Rat{}
	for _, stream := range []string{"intervals", "tokens"} {
		for page := 0; page < 100; page++ {
			path := "/v1/usage/export?consumer=" + consumer + "&stream=" + stream + "&limit=1000"
			first := billingCall(t, token, "GET", path, nil)
			second := billingCall(t, token, "GET", path, nil)
			var response struct {
				Events []struct {
					ID   string
					Data struct {
						Tenant, IntervalID, RequestID string
						Pricing                       struct{ Amount string }
					}
				}
				Next struct {
					At time.Time
					ID string
				}
			}
			if json.Unmarshal(first, &response) != nil {
				t.Fatal("invalid CloudEvents page")
			}
			if len(response.Events) == 0 {
				break
			}
			var replay struct{ Events []json.RawMessage }
			if json.Unmarshal(second, &replay) != nil || len(replay.Events) != len(response.Events) {
				t.Fatal("unacknowledged export replay changed")
			}
			for _, event := range response.Events {
				if seen[event.ID] {
					continue
				}
				seen[event.ID] = true
				if event.Data.Tenant != tenant {
					continue
				}
				id := event.Data.IntervalID
				if id == "" {
					id = event.Data.RequestID
				}
				if _, wanted := lines[id]; wanted {
					exported[id] = decimal(t, event.Data.Pricing.Amount)
				}
			}
			billingCall(t, token, "POST", "/v1/usage/export/ack", map[string]any{"consumer": consumer, "stream": stream, "at": response.Next.At, "id": response.Next.ID})
			if page == 99 {
				t.Fatal("export pagination exceeded bound")
			}
		}
	}
	eventTotal := new(big.Rat)
	for id, expectedLine := range lines {
		value := exported[id]
		if value == nil {
			t.Error("closed report line missing from CloudEvents", id)
			continue
		}
		if value.Cmp(expectedLine) != 0 {
			t.Error("CloudEvents line amount differs", id)
		}
		eventTotal.Add(eventTotal, value)
	}
	if eventTotal.Cmp(expected) != 0 {
		t.Error("CloudEvents total differs")
	}
	again := billingCall(t, token, "POST", path, nil)
	var replay billingReport
	if json.Unmarshal(again, &replay) != nil || decimal(t, replay.Total).Cmp(expected) != 0 {
		t.Error("closed-period replay changed total")
	}
	r.Measured["reportTotal"] = report.Total
	r.Measured["cloudEventsTotal"] = eventTotal.FloatString(9)
	r.Measured["aepFeedTotal"] = aepTotal.FloatString(9)
	r.Measured["usageReportTotal"] = hourlyTotal.FloatString(9)
	// No access to AEP tenants is authorized in this task. The wire feed is
	// verified here; an actual AEP journal receipt remains an explicit boundary.
	r.Status = "partial"
	r.Reason = "export wire formats verified; actual AEP cost journal ingestion requires separately authorized AEP access"
}

func init() { drivers["D8"] = noDoubleBilling; drivers["D9"] = exportParity }
