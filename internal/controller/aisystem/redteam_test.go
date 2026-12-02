package aisystem

import (
	"encoding/json"
	"k8s.io/apimachinery/pkg/api/meta"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRedTeamJobReportIntoEvaluation(t *testing.T) {
	for _, engine := range []string{"garak", "pyrit"} {
		t.Run(engine, func(t *testing.T) {
			e := evaluation()
			e.Spec.Suite.Kind = "safety"
			e.Spec.Suite.Engine = engine
			job, err := BuildJob(e, "redteam@sha256:"+strings.Repeat("a", 64), "https://model/v1", "test")
			if err != nil {
				t.Fatal(err)
			}
			var config map[string]any
			if json.Unmarshal([]byte(job.Spec.Template.Spec.Containers[0].Env[0].Value), &config) != nil {
				t.Fatal("bad runner config")
			}
			suite := config["evaluation"].(map[string]any)["suite"].(map[string]any)
			if suite["engine"] != engine {
				t.Fatal("engine lost")
			}
			if *job.Spec.BackoffLimit != 0 || *job.Spec.ActiveDeadlineSeconds != 3600 || *job.Spec.Template.Spec.AutomountServiceAccountToken {
				t.Fatal("unsafe red-team job")
			}
			ep := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: e.Spec.Endpoint, Namespace: e.Namespace}, Spec: api.InferenceEndpointSpec{Revisions: []api.EndpointRevision{{Name: e.Spec.Revision, Digest: e.Spec.Digest, Model: api.ModelReference{Name: "test"}}}}, Status: api.InferenceEndpointStatus{State: api.EndpointReady, ServiceURL: "https://target/v1", Revisions: []api.RevisionStatus{{Name: e.Spec.Revision, Digest: e.Spec.Digest}}}}
			management := fake.NewClientBuilder().WithScheme(scheme()).WithObjects(e, ep).WithStatusSubresource(e).Build()
			job.UID = "job-uid"
			job.Status.Succeeded = 1
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: e.Namespace, Labels: map[string]string{"job-name": job.Name}, OwnerReferences: []metav1.OwnerReference{{Kind: "Job", UID: job.UID}}}, Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{Name: "runner", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: `{"scores":{"failure_rate":0.01,"attempts":100}}`}}}}}}
			remote := fake.NewClientBuilder().WithScheme(scheme()).WithObjects(job, pod).Build()
			resolver := workload.NewFake()
			resolver.Add(e.Namespace, workload.KindAppCluster, remote)
			r := &EvaluationReconciler{Client: management, Resolver: resolver, RedTeamImage: "redteam@sha256:" + strings.Repeat("a", 64)}
			if _, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e)}); err != nil {
				t.Fatal(err)
			}
			var result api.Evaluation
			if err = management.Get(t.Context(), client.ObjectKeyFromObject(e), &result); err != nil {
				t.Fatal(err)
			}
			if result.Status.Phase != "Complete" || result.Status.Scores["failure_rate"] != 0.01 || result.Status.Scores["attempts"] != 100 {
				t.Fatal(result.Status)
			}
			var jobs batchv1.JobList
			_ = management.List(t.Context(), &jobs)
			if len(jobs.Items) != 0 {
				t.Fatal("red team ran on management")
			}
		})
	}
}

func TestPeriodicSafetyScheduleWithoutCanary(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	spec := evaluation().Spec
	spec.Suite.Kind = "safety"
	spec.Suite.Engine = "pyrit"
	schedule := &api.EvaluationSchedule{ObjectMeta: metav1.ObjectMeta{Name: "daily", Namespace: "tenant-bank-nonprod", UID: "schedule", Generation: 1}, Spec: api.EvaluationScheduleSpec{Organization: "bank", Mode: "monitor", Interval: metav1.Duration{Duration: time.Minute}, Template: spec, MaxFailurePercent: ptr(int32(1))}}
	c := fake.NewClientBuilder().WithScheme(scheme()).WithObjects(schedule).WithStatusSubresource(schedule, &api.Evaluation{}).Build()
	r := &ScheduleReconciler{Client: c, Now: func() time.Time { return now }}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(schedule)}
	for range 2 {
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	var evaluations api.EvaluationList
	_ = c.List(t.Context(), &evaluations)
	if len(evaluations.Items) != 1 {
		t.Fatalf("duplicate/absent scheduled run: %d", len(evaluations.Items))
	}
	e := &evaluations.Items[0]
	e.Status.Phase = "Complete"
	e.Status.Scores = map[string]float64{"failure_rate": .02, "attempts": 100}
	if err := c.Status().Update(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	_ = c.Get(t.Context(), req.NamespacedName, schedule)
	if !meta.IsStatusConditionFalse(schedule.Status.Conditions, "Healthy") || schedule.Status.RollbackRequest != "" {
		t.Fatal(schedule.Status)
	}
	_ = c.List(t.Context(), &evaluations)
	if len(evaluations.Items) != 2 {
		t.Fatal("monitor stopped after failed threshold")
	}
}
