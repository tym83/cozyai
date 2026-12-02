//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"math"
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
}

// Read the API server's own audit stream and kubelet Events directly. Neither
// lifecycle_events nor reconciliation_reports is used as the expected baseline.
func independentLifetimes(t *testing.T, tenant string, from, to time.Time) map[string]*auditLifetime {
	t.Helper()
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), time.Minute)
	defer c()
	pods, err := k.CoreV1().Pods(tenant).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	observed := map[string]*auditLifetime{}
	since := metav1.NewTime(from)
	limit := int64(16 << 20)
	for _, pod := range pods.Items {
		for _, container := range pod.Spec.Containers {
			if !strings.Contains(container.Name, "apiserver") && !strings.Contains(container.Name, "audit") {
				continue
			}
			raw, err := k.CoreV1().Pods(tenant).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container.Name, SinceTime: &since, LimitBytes: &limit}).DoRaw(ctx)
			if err != nil {
				t.Fatal("independent API audit stream unavailable")
			}
			for _, line := range strings.Split(string(raw), "\n") {
				var event struct {
					APIVersion, Kind, Stage, Verb, AuditID string
					StageTimestamp                         time.Time
					ObjectRef                              struct{ Resource, Namespace, UID string }
					ResponseObject                         struct{ Metadata struct{ UID string } }
					ResponseStatus                         struct{ Code int }
				}
				if json.Unmarshal([]byte(line), &event) != nil || !strings.HasPrefix(event.APIVersion, "audit.k8s.io/") || event.Stage != "ResponseComplete" || event.ObjectRef.Resource != "pods" || event.ResponseStatus.Code >= 400 || event.StageTimestamp.Before(from) || event.StageTimestamp.After(to) {
					continue
				}
				if event.ObjectRef.Namespace != tenant && !strings.HasPrefix(event.ObjectRef.Namespace, "cozyai-e2e") {
					continue
				}
				uid := event.ObjectRef.UID
				if uid == "" {
					uid = event.ResponseObject.Metadata.UID
				}
				if uid == "" {
					continue
				}
				v := observed[uid]
				if v == nil {
					v = &auditLifetime{UID: uid}
					observed[uid] = v
				}
				switch event.Verb {
				case "create":
					v.Created = event.StageTimestamp
					v.AuditIDs = append(v.AuditIDs, event.AuditID)
				case "delete":
					v.Deleted = event.StageTimestamp
					v.AuditIDs = append(v.AuditIDs, event.AuditID)
				}
			}
		}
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
	r.Measured["independentAuditObjects"] = len(baseline)
	if len(baseline) == 0 {
		t.Fatal("no independent Kubernetes audit evidence; interval-derived timestamps cannot substitute")
	}
	db := usageDB(t)
	rows, err := db.Query(context.Background(), `SELECT object_uid, product, sum(extract(epoch FROM least(coalesce(end_at,checkpoint_at),$3)-greatest(start_at,$2))) FROM usage_intervals WHERE tenant=$1 AND start_at<$3 AND coalesce(end_at,checkpoint_at)>$2 AND billable GROUP BY object_uid,product`, tenant, from, to)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var expected, totalError [2]float64
	counts := [2]int{}
	missing := 0
	evidence := []auditLifetime{}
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
		if v == nil || v.Created.IsZero() || v.Deleted.IsZero() || v.Started.IsZero() || v.Killing.IsZero() {
			missing++
			continue
		}
		start, end := v.Started, v.Killing
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		seconds := end.Sub(start).Seconds()
		if seconds <= 0 {
			t.Error("invalid independent lifetime")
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
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	r.Measured["independentLifetimes"] = evidence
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
		r.Measured[label+"DriftPercent"] = percent
		r.Measured[label+"Compared"] = counts[i]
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
