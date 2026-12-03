package aisystem

import (
	api "github.com/tym83/cozyai/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
	"time"
)

func TestScheduleCreatesOneRollback(t *testing.T) {
	scheme := scheme()
	gv := schema.GroupVersion{Group: "aep.aenix.io", Version: "v1alpha1"}
	scheme.AddKnownTypeWithName(gv.WithKind("ChangeRequest"), &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(gv.WithKind("ChangeRequestList"), &unstructured.UnstructuredList{})
	current := evaluation()
	current.Namespace = "tenant-bank-prod"
	current.Spec.Revision = "canary"
	current.Status = api.EvaluationStatus{Phase: "Complete", Scores: map[string]float64{"score": 0.7}}
	baseline := current.DeepCopy()
	baseline.Name = "baseline"
	baseline.UID = "baseline"
	baseline.Spec.Revision = "prod"
	baseline.Status.Scores = map[string]float64{"score": 0.9}
	schedule := &api.EvaluationSchedule{ObjectMeta: metav1.ObjectMeta{Name: "schedule", Namespace: current.Namespace, UID: "schedule"}, Spec: api.EvaluationScheduleSpec{Organization: "bank", Template: current.Spec, Baseline: baseline.Name, Interval: metav1.Duration{Duration: time.Hour}, Metric: "score", MaxRegressionPercent: 10}, Status: api.EvaluationScheduleStatus{LastEvaluation: current.Name}}
	ep := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: current.Spec.Endpoint, Namespace: current.Namespace}, Spec: api.InferenceEndpointSpec{Revisions: []api.EndpointRevision{{Name: "prod", Digest: baseline.Spec.Digest, Weight: 90}, {Name: "canary", Digest: current.Spec.Digest, Weight: 10}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current, baseline, schedule, ep).WithStatusSubresource(schedule).Build()
	r := &ScheduleReconciler{Client: c}
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(schedule)}); err != nil {
			t.Fatal(err)
		}
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gv.WithKind("ChangeRequestList"))
	if err := c.List(t.Context(), list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("%d requests", len(list.Items))
	}
	request := list.Items[0]
	operation, _, _ := unstructured.NestedString(request.Object, "spec", "operation")
	if operation != "model-rollback" || request.GetNamespace() != "tenant-bank" {
		t.Fatalf("%+v", request.Object)
	}
	var got api.InferenceEndpoint
	_ = c.Get(t.Context(), client.ObjectKeyFromObject(ep), &got)
	if got.Spec.Revisions[0].Weight != 90 {
		t.Fatal("controller applied rollback itself")
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(schedule), schedule); err != nil {
		t.Fatal(err)
	}
	schedule.Spec.Organization = "other"
	if err := c.Update(t.Context(), schedule); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(schedule)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(schedule), schedule); err != nil {
		t.Fatal(err)
	}
	if schedule.Status.Conditions[0].Reason != "OrganizationMismatch" {
		t.Fatal("cross-organization rollback was allowed")
	}

}
