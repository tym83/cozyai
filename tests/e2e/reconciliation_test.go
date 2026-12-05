//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type auditLifetime struct {
	UID                                string `json:"uid"`
	Created, Deleted, Started, Killing time.Time
	AuditIDs                           []string `json:"auditIDs"`
	Resource, Node                     string
	Billable                           bool
	Spans                              []auditSpan
	Observed                           time.Time
}

// Read the API server's own audit stream and kubelet Events directly. Neither
// lifecycle_events nor reconciliation_reports is used as the expected baseline.
func independentLifetimes(t *testing.T, tenant string, from, to time.Time) map[string]*auditLifetime {
	t.Helper()
	cfg := managementConfig(t)
	cfg.Timeout = 3 * time.Minute
	k, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 7*time.Minute)
	defer c()
	pods, err := k.CoreV1().Pods(tenant).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	observed := map[string]*auditLifetime{}
	// Read the measurement window with a small overlap. Container start/finish
	// timestamps come from API responses; coverage checks below still reject
	// incomplete lifetimes. Reading seven unrelated days can exhaust the log
	// response before the requested window is available.
	since := metav1.NewTime(from.Add(-time.Minute))
	var records []auditRecord
	limit := int64(64 << 20)
	for _, pod := range pods.Items {
		for _, container := range pod.Spec.Containers {
			if !strings.Contains(container.Name, "apiserver") && !strings.Contains(container.Name, "audit") {
				continue
			}
			raw, err := k.CoreV1().Pods(tenant).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container.Name, SinceTime: &since, LimitBytes: &limit}).DoRaw(ctx)
			if err != nil {
				t.Fatalf("independent API audit stream unavailable for %s/%s: %v", pod.Name, container.Name, err)
			}
			if int64(len(raw)) >= limit {
				t.Fatal("audit log truncated; complete independent evidence required")
			}
			for _, line := range strings.Split(string(raw), "\n") {
				var event auditRecord
				if json.Unmarshal([]byte(line), &event) == nil && strings.HasPrefix(event.APIVersion, "audit.k8s.io/") && event.Stage == "ResponseComplete" && event.ResponseStatus.Code >= 200 && event.ResponseStatus.Code < 400 {
					records = append(records, event)
				}
			}
		}
	}
	sort.SliceStable(records, func(i, j int) bool { return records[i].StageTimestamp.Before(records[j].StageTimestamp) })
	seen := map[string]bool{}
	for _, event := range records {
		if seen[event.AuditID] || event.AuditID == "" {
			continue
		}
		seen[event.AuditID] = true
		observeAudit(observed, event, tenant)
	}

	raw, err := cp(strings.TrimPrefix(tenant, "tenant-"), nil, "get", "events", "--all-namespaces", "-o", "json")
	if err != nil {
		t.Fatal("independent kubelet events unavailable")
	}
	var events corev1.EventList
	if json.Unmarshal(raw, &events) != nil {
		t.Fatal("invalid kubelet Events")
	}
	for _, event := range events.Items {
		v := observed[string(event.InvolvedObject.UID)]
		if v == nil {
			continue
		}
		if event.Source.Component != "kubelet" && event.ReportingController != "kubelet" {
			continue
		}
		at := event.EventTime.Time
		if at.IsZero() {
			at = event.FirstTimestamp.Time
		}
		if at.IsZero() {
			continue
		}
		switch event.Reason {
		case "Started":
			if v.Started.IsZero() || at.Before(v.Started) {
				v.Started = at
			}
		case "Killing":
			if at.After(v.Killing) {
				v.Killing = at
			}
		}
	}
	return observed
}

func auditDrift(t *testing.T, r *result, tenant string, from, to time.Time, strict bool) {
	baseline := independentLifetimes(t, tenant, from, to)
	// The privileged guest Job records its restored wall clock immediately before
	// poweroff; this evidence is independent of the meter and its agent.
	if chaos, ok := r.Measured["chaos"].(map[string]any); ok && chaos["nodeStopped"] == true {
		stamp, ok := chaos["shutdownUnixSeconds"].(float64)
		if !ok {
			t.Fatal("independent shutdown timestamp missing")
		}
		end := time.Unix(0, int64(stamp*1e9)).UTC()
		for uid, v := range baseline {
			if uid == chaos["nodeUID"] || v.Resource == "pods" && v.Node == chaos["nodeName"] && v.Killing.IsZero() {
				v.Killing = end
				if v.Resource == "nodes" {
					for i := range v.Spans {
						if v.Spans[i].Start.Before(end) && (v.Spans[i].End.IsZero() || v.Spans[i].End.After(end)) {
							v.Spans[i].End = end
						}
					}
				}
			}
		}
	}
	r.Measured["independentAuditObjects"] = len(baseline)
	if len(baseline) == 0 {
		t.Fatal("no independent Kubernetes audit evidence; interval-derived timestamps cannot substitute")
	}
	db := usageDB(t)
	selected := []string{}
	if ids, ok := r.Measured["chaosObjectUIDs"].([]string); ok {
		selected = ids
	}
	selectedSet := map[string]bool{}
	for _, id := range selected {
		selectedSet[id] = true
	}
	rows, err := db.Query(context.Background(), `SELECT object_uid, product, sum(extract(epoch FROM least(coalesce(end_at,checkpoint_at),$3)-greatest(start_at,$2))) FROM usage_intervals WHERE tenant=$1 AND start_at<$3 AND coalesce(end_at,checkpoint_at)>$2 AND billable AND (cardinality($4::text[])=0 OR object_uid=ANY($4)) GROUP BY object_uid,product`, tenant, from, to, selected)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var expected, totalError [2]float64
	counts := [2]int{}
	missing := 0
	evidence := []auditLifetime{}
	compared := map[string]bool{}
	for rows.Next() {
		var uid, product string
		var measured float64
		if err := rows.Scan(&uid, &product, &measured); err != nil {
			t.Fatal(err)
		}
		if product == "volume" {
			continue
		}
		v := baseline[uid]
		if v == nil {
			missing++
			continue
		}
		seconds, complete := auditSeconds(v, from, to)
		if !complete || seconds <= 0 {
			missing++
			continue
		}

		index := 0
		if product == "vm" || product == "warm-node" {
			index = 1
		}
		expected[index] += seconds
		totalError[index] += math.Abs(seconds - measured)
		counts[index]++
		evidence = append(evidence, *v)
		compared[uid] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for uid, v := range baseline {
		if !v.Billable || compared[uid] || len(selectedSet) > 0 && !selectedSet[uid] {
			continue
		}
		if seconds, complete := auditSeconds(v, from, to); complete && seconds > 0 {
			missing++
		}
	}
	r.Measured["independentLifetimes/"+tenant] = evidence
	r.Measured["missingAuditEvidence"] = missing
	if missing != 0 {
		t.Error("billable intervals lack independent audit/kubelet evidence", missing)
	}
	for i, label := range []string{"shared", "dedicated"} {
		if counts[i] == 0 || expected[i] <= 0 {
			t.Error("no comparable " + label + " lifetimes")
			continue
		}
		percent := 100 * totalError[i] / expected[i]
		threshold := []float64{0.5, 0.1}[i]
		r.Measured[tenant+"/"+label+"DriftPercent"] = percent
		r.Measured[tenant+"/"+label+"Compared"] = counts[i]
		if percent > threshold || strict && percent == threshold {
			t.Error(label+" drift exceeds error budget", percent)
		}
	}
}

func dailyReconciliation(t *testing.T, r *result) {
	to := time.Now().UTC().Truncate(24 * time.Hour)
	from := to.Add(-24 * time.Hour)
	r.Measured["windowStart"] = from
	r.Measured["windowEnd"] = to
	for _, tenant := range []string{"tenant-aicust1", "tenant-aicust2"} {
		t.Run(tenant, func(t *testing.T) { auditDrift(t, r, tenant, from, to, true) })
	}
}
func init() { drivers["D3"] = dailyReconciliation }
