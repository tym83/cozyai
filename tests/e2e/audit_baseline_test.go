//go:build e2e

package e2e

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type (
	auditSpan   struct{ Start, End time.Time }
	auditRecord struct {
		APIVersion, Stage, Verb, AuditID string
		StageTimestamp                   time.Time
		ObjectRef                        struct{ Resource, Namespace, UID string }
		ResponseObject                   json.RawMessage
		ResponseStatus                   struct{ Code int }
	}
)

// Only independent API-server response objects supply runtime timestamps.
// Container restarts retain separate spans; node reservations can reopen.
func observeAudit(out map[string]*auditLifetime, e auditRecord, tenant string) {
	switch e.ObjectRef.Resource {
	case "pods", "nodes", "virtualmachineinstances":
	default:
		return
	}
	switch e.Verb {
	case "create", "update", "patch", "delete":
	default:
		return
	}
	var obj unstructured.Unstructured
	if json.Unmarshal(e.ResponseObject, &obj) != nil || obj.GetUID() == "" {
		return
	}
	if obj.GetLabels()["ai.aenix.io/tenant"] != tenant && obj.GetNamespace() != tenant && !strings.HasPrefix(obj.GetNamespace(), "cozyai-e2e") {
		return
	}
	uid := string(obj.GetUID())
	v := out[uid]
	if v == nil {
		v = &auditLifetime{UID: uid, Resource: e.ObjectRef.Resource, Created: obj.GetCreationTimestamp().Time}
		out[uid] = v
	}
	v.Billable = v.Billable || obj.GetLabels()["ai.aenix.io/billable"] == "true" || e.ObjectRef.Resource == "nodes" && obj.GetLabels()["ai.aenix.io/warm"] == "true"
	v.Observed = e.StageTimestamp
	v.AuditIDs = append(v.AuditIDs, e.AuditID)
	if e.Verb == "delete" {
		v.Deleted = e.StageTimestamp
	}
	switch e.ObjectRef.Resource {
	case "pods":
		var pod corev1.Pod
		if json.Unmarshal(e.ResponseObject, &pod) != nil {
			return
		}
		v.Node = pod.Spec.NodeName
		for _, status := range pod.Status.ContainerStatuses {
			if state := status.State.Running; state != nil {
				mergeAuditSpan(v, state.StartedAt.Time, time.Time{})
			}
			if state := status.State.Terminated; state != nil {
				mergeAuditSpan(v, state.StartedAt.Time, state.FinishedAt.Time)
			}
			if state := status.LastTerminationState.Terminated; state != nil {
				mergeAuditSpan(v, state.StartedAt.Time, state.FinishedAt.Time)
			}
		}
	case "nodes":
		var node corev1.Node
		if json.Unmarshal(e.ResponseObject, &node) != nil {
			return
		}
		v.Node = node.Name
		ready := false
		boundary := e.StageTimestamp
		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady {
				ready = condition.Status == corev1.ConditionTrue
				if !ready && !condition.LastTransitionTime.IsZero() {
					boundary = condition.LastTransitionTime.Time
				}
			}
		}
		active := ready && node.Labels["ai.aenix.io/warm"] == "true" && node.DeletionTimestamp == nil
		open := len(v.Spans) > 0 && v.Spans[len(v.Spans)-1].End.IsZero()
		if active && !open {
			v.Spans = append(v.Spans, auditSpan{Start: e.StageTimestamp})
		}
		if !active && open {
			v.Spans[len(v.Spans)-1].End = boundary
		}
	case "virtualmachineinstances":
		transitions, _, _ := unstructured.NestedSlice(obj.Object, "status", "phaseTransitionTimestamps")
		var start, end time.Time
		for _, entry := range transitions {
			m, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			stamp, _ := m["phaseTransitionTimestamp"].(string)
			at, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil {
				continue
			}
			switch m["phase"] {
			case "Running":
				start = at
			case "Succeeded", "Failed":
				end = at
			}
		}
		mergeAuditSpan(v, start, end)
	}
}

func mergeAuditSpan(v *auditLifetime, start, end time.Time) {
	if start.IsZero() {
		return
	}
	for i := range v.Spans {
		if v.Spans[i].Start.Equal(start) {
			if !end.IsZero() {
				v.Spans[i].End = end
			}
			return
		}
	}
	v.Spans = append(v.Spans, auditSpan{Start: start, End: end})
}

// Union container spans so sidecars do not double-count pod runtime. An open
// span is usable only with an independent observation at/after the window end.
func auditSeconds(v *auditLifetime, from, to time.Time) (float64, bool) {
	spans := append([]auditSpan(nil), v.Spans...)
	for i := range spans {
		if spans[i].End.IsZero() && !v.Killing.IsZero() {
			spans[i].End = v.Killing
		}
	}
	if len(spans) == 0 && !v.Started.IsZero() && !v.Killing.IsZero() {
		spans = append(spans, auditSpan{v.Started, v.Killing})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].Start.Before(spans[j].Start) })
	var total float64
	var last time.Time
	for _, span := range spans {
		start, end := span.Start, span.End
		if end.IsZero() {
			if v.Observed.Before(to) {
				return 0, false
			}
			end = to
		}
		if end.Before(start) {
			return 0, false
		}
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		if start.Before(last) {
			start = last
		}
		if end.After(start) {
			total += end.Sub(start).Seconds()
			last = end
		}
	}
	return total, len(spans) > 0
}

func TestLocalIndependentAuditSpans(t *testing.T) {
	at := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	v := &auditLifetime{Observed: at.Add(time.Minute)}
	mergeAuditSpan(v, at, at.Add(10*time.Second))
	mergeAuditSpan(v, at, at.Add(10*time.Second))
	mergeAuditSpan(v, at.Add(5*time.Second), at.Add(12*time.Second))
	mergeAuditSpan(v, at.Add(20*time.Second), at.Add(30*time.Second))
	seconds, ok := auditSeconds(v, at, at.Add(time.Minute))
	if !ok || seconds != 22 {
		t.Fatalf("overlapping containers/restart gap: %v %v", seconds, ok)
	}
	mergeAuditSpan(v, at.Add(40*time.Second), time.Time{})
	seconds, ok = auditSeconds(v, at, at.Add(time.Minute))
	if !ok || seconds != 42 {
		t.Fatalf("observed open span: %v %v", seconds, ok)
	}
	if _, ok = auditSeconds(v, at, at.Add(2*time.Minute)); ok {
		t.Fatal("unobserved open lifetime accepted")
	}
}

func TestLocalDedicatedAuditLifetimes(t *testing.T) {
	at := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	out := map[string]*auditLifetime{}
	emit := func(resource, uid string, offset int, status map[string]any, warm string) {
		stamp := at.Add(time.Duration(offset) * time.Second)
		obj := map[string]any{"apiVersion": "v1", "kind": "Node", "metadata": map[string]any{"name": uid, "uid": uid, "namespace": "tenant-aicust1", "creationTimestamp": at.Format(time.RFC3339), "labels": map[string]any{"ai.aenix.io/tenant": "tenant-aicust1", "ai.aenix.io/billable": "true", "ai.aenix.io/warm": warm}}, "status": status}
		raw, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		e := auditRecord{Verb: "patch", AuditID: uid + stamp.String(), StageTimestamp: stamp, ResponseObject: raw}
		e.ObjectRef.Resource = resource
		observeAudit(out, e, "tenant-aicust1")
	}
	ready := func(value string, offset int) map[string]any {
		return map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": value, "lastTransitionTime": at.Add(time.Duration(offset) * time.Second).Format(time.RFC3339)}}}
	}
	emit("nodes", "node", 1, ready("True", 0), "true")
	emit("nodes", "node", 10, ready("True", 0), "false")
	emit("nodes", "node", 20, ready("True", 0), "true")
	emit("nodes", "node", 30, ready("False", 29), "true")
	seconds, ok := auditSeconds(out["node"], at, at.Add(time.Minute))
	if !ok || seconds != 18 {
		t.Fatalf("two warm reservations: %v %v", seconds, ok)
	}
	emit("virtualmachineinstances", "vm", 30, map[string]any{"phaseTransitionTimestamps": []any{map[string]any{"phase": "Running", "phaseTransitionTimestamp": at.Add(5 * time.Second).Format(time.RFC3339)}, map[string]any{"phase": "Succeeded", "phaseTransitionTimestamp": at.Add(25 * time.Second).Format(time.RFC3339)}}}, "")
	seconds, ok = auditSeconds(out["vm"], at, at.Add(time.Minute))
	if !ok || seconds != 20 {
		t.Fatalf("VMI timestamps: %v %v", seconds, ok)
	}
	if !out["node"].Billable || !out["vm"].Billable {
		t.Fatal("billable identity lost")
	}
}
