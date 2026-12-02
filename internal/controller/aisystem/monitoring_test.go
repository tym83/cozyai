package aisystem

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"math"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
	"time"
)

func TestMonitoringThresholds(t *testing.T) {
	now := time.Now().UTC()
	thresholds := &api.MonitoringThresholds{MaxDrift: .1, MinQuality: .9, MaxFailureRate: .01, MaxAgeSeconds: 300}
	base := api.Evaluation{Status: api.EvaluationStatus{Phase: "Complete", CompletedAt: ptr(metav1.NewTime(now)), Scores: map[string]float64{"drift": .1, "quality": .9, "failure_rate": .01}}}
	for _, tc := range []struct {
		name    string
		edit    func(*api.Evaluation)
		healthy bool
	}{
		{"boundary", func(e *api.Evaluation) {}, true},
		{"drift", func(e *api.Evaluation) { e.Status.Scores["drift"] = .10001 }, false},
		{"quality", func(e *api.Evaluation) { e.Status.Scores["quality"] = .89999 }, false},
		{"failure", func(e *api.Evaluation) { e.Status.Scores["failure_rate"] = .01001 }, false},
		{"missing", func(e *api.Evaluation) { delete(e.Status.Scores, "quality") }, false},
		{"nan", func(e *api.Evaluation) { e.Status.Scores["drift"] = math.NaN() }, false},
		{"stale", func(e *api.Evaluation) { e.Status.CompletedAt = ptr(metav1.NewTime(now.Add(-301 * time.Second))) }, false},
		{"future", func(e *api.Evaluation) { e.Status.CompletedAt = ptr(metav1.NewTime(now.Add(time.Second))) }, false},
		{"failed", func(e *api.Evaluation) { e.Status.Phase = "Failed" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := base.DeepCopy()
			tc.edit(e)
			got, _ := monitoringHealth(e, thresholds, now)
			if got != tc.healthy {
				t.Fatal(got)
			}
		})
	}
}
func TestProductionMonitoringSchedulesAndAlerts(t *testing.T) {
	now := time.Now().UTC()
	e := evaluation()
	e.Namespace = "tenant-bank-prod"
	e.Status = api.EvaluationStatus{Phase: "Complete", CompletedAt: ptr(metav1.NewTime(now)), Scores: map[string]float64{"drift": .2, "quality": .95, "failure_rate": 0}}
	s := &api.EvaluationSchedule{ObjectMeta: metav1.ObjectMeta{Name: "monitor", Namespace: e.Namespace, UID: "monitor"}, Spec: api.EvaluationScheduleSpec{Organization: "bank", Template: e.Spec, Interval: metav1.Duration{Duration: time.Minute}, Monitoring: &api.MonitoringThresholds{MaxDrift: .1, MinQuality: .9, MaxFailureRate: .01, MaxAgeSeconds: 300}}, Status: api.EvaluationScheduleStatus{LastEvaluation: e.Name, LastScheduledAt: ptr(metav1.NewTime(now))}}
	ep := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: e.Spec.Endpoint, Namespace: e.Namespace}, Spec: api.InferenceEndpointSpec{Revisions: []api.EndpointRevision{{Name: e.Spec.Revision, Digest: e.Spec.Digest, Weight: 100}}}}
	c := fake.NewClientBuilder().WithScheme(scheme()).WithObjects(s, e, ep).WithStatusSubresource(s).Build()
	r := ScheduleReconciler{Client: c, Now: func() time.Time { return now }}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), req.NamespacedName, s); err != nil {
		t.Fatal(err)
	}
	if meta.IsStatusConditionTrue(s.Status.Conditions, "MonitoringHealthy") {
		t.Fatal("breach not detected")
	}
	version := s.ResourceVersion
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), req.NamespacedName, s); err != nil {
		t.Fatal(err)
	}
	if s.ResourceVersion != version {
		t.Fatal("unchanged monitoring status caused another write")
	}
	now = now.Add(time.Minute)
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	var list api.EvaluationList
	if err := c.List(t.Context(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("duplicate scheduled jobs: %d", len(list.Items))
	}
	if err := c.Get(t.Context(), req.NamespacedName, s); err != nil {
		t.Fatal(err)
	}
	if s.Status.RollbackRequest != "" {
		t.Fatal("monitoring wrote rollback")
	}
}
