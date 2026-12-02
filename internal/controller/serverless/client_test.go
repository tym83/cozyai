package serverless

import (
	"context"
	"testing"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type queue struct {
	snapshot Snapshot
	drains   []string
}

func (q *queue) Queue(context.Context, string) (Snapshot, error) { return q.snapshot, nil }
func (q *queue) Drain(_ context.Context, _, id string) (bool, error) {
	q.drains = append(q.drains, id)
	return true, nil
}
func TestReconcileUsesWorkloadAndSpecificIdlePods(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	labels := map[string]string{api.LabelEndpoint: "ep", api.LabelTenant: "tenant", api.LabelBillable: "true"}
	template := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "workers", GenerateName: "worker-", Labels: labels}}
	busy := template.DeepCopy()
	busy.Name = "busy"
	busy.Status.Phase = corev1.PodRunning
	idle := template.DeepCopy()
	idle.Name = "idle"
	idle.Status.Phase = corev1.PodRunning
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(busy, idle).Build()
	cluster := workload.NewFake().Add("tenant", workload.KindComputePlane, cl)
	q := &queue{snapshot: Snapshot{Workers: []Worker{{ID: "busy", Busy: true}, {ID: "idle", IdleSince: time.Now().Add(-time.Hour)}}}}
	if e := ReconcileWorkers(t.Context(), q, cluster, "ep", Policy{Max: 10}, template, time.Now()); e != nil {
		t.Fatal(e)
	}
	var pods corev1.PodList
	if e := cl.List(t.Context(), &pods, client.InNamespace("workers")); e != nil {
		t.Fatal(e)
	}
	if len(pods.Items) != 1 || pods.Items[0].Name != "busy" || len(q.drains) != 1 || q.drains[0] != "idle" {
		t.Fatalf("pods=%v drain=%v", pods.Items, q.drains)
	}
	if e := ReconcileWorkers(t.Context(), q, nil, "ep", Policy{}, template, time.Now()); e == nil {
		t.Fatal("accepted missing workload")
	}
}
func TestWorkerEnvironment(t *testing.T) {
	if _, e := WorkerEnvironment("http://cozyai-serverless.cozy-ai", "ep", "token"); e == nil {
		t.Fatal("accepted non-HTTPS base")
	}
	env, e := WorkerEnvironment("https://ai.workshop.aenix.io", "ep", "token")
	if e != nil || len(env) != 7 {
		t.Fatal(env, e)
	}
	if env[2].Value != "" || env[2].ValueFrom.SecretKeyRef.Name != "token" {
		t.Fatal("plaintext token")
	}
}
