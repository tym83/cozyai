package workbench

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestIngestionWorkerPlanIsScopedAndDurable(t *testing.T) {
	k, c := ingestionFixture()
	objects, workload, err := renderIngestionWorker(k, c)
	if err != nil {
		t.Fatal(err)
	}
	if *workload.Spec.Replicas != 2 || len(workload.Spec.VolumeClaimTemplates) != 1 || workload.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted != appsv1.RetainPersistentVolumeClaimRetentionPolicyType || workload.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled != appsv1.RetainPersistentVolumeClaimRetentionPolicyType {
		t.Fatal("audit spool is not per-replica and retained")
	}
	container := workload.Spec.Template.Spec.Containers[0]
	if container.ReadinessProbe.Exec.Command[1] != "--probe-ready" || container.LivenessProbe.Exec.Command[1] != "--probe-live" || container.StartupProbe.FailureThreshold != 60 || len(container.Ports) != 0 {
		t.Fatal("invalid private health probes")
	}
	role := objects[1].(*rbacv1.Role)
	if len(role.Rules) != 2 || len(role.Rules[0].Verbs) != 1 || role.Rules[0].Verbs[0] != "create" || len(role.Rules[1].ResourceNames) != 2 {
		t.Fatal("unbounded request RBAC")
	}
	for _, rule := range role.Rules {
		if len(rule.Resources) != 1 || rule.Resources[0] != "leases" {
			t.Fatal("non-request base privileges")
		}
	}
	paths := map[string]bool{}
	for _, projection := range workload.Spec.Template.Spec.Volumes[1].Projected.Sources {
		if projection.Secret == nil {
			t.Fatal("unexpected credential source")
		}
		for _, item := range projection.Secret.Items {
			if paths[item.Path] {
				t.Fatal("credential path collision")
			}
			paths[item.Path] = true
		}
	}
	if len(paths) != 8 || !paths["source-policies.json"] || !paths["gateway-token"] || !paths["audit-token"] {
		t.Fatal("incomplete credential projection", paths)
	}
	oldRevision := workload.Spec.Template.Annotations["ai.aenix.io/config-revision"]
	c.Ingestion[0].GatewayTokenSecret = "rotated-reference"
	_, next, err := renderIngestionWorker(k, c)
	if err != nil {
		t.Fatal(err)
	}
	if next.Spec.Template.Annotations["ai.aenix.io/config-revision"] == oldRevision {
		t.Fatal("credential reference did not force retirement")
	}
}

func TestIngestionRetiresBindingBeforeChangedWorkers(t *testing.T) {
	k, c := ingestionFixture()
	objects, workload, err := renderIngestionWorker(k, c)
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: workload.Name + "-0", Namespace: k.Namespace, Labels: ingestionPodLabels(k)}}
	objects = append(objects, workload, pod)
	cl := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(objects...).Build()
	c.Ingestion[0].GatewayTokenSecret = "new-reference"
	_, desired, err := renderIngestionWorker(k, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := retireChangedIngestion(t.Context(), cl, k, desired); err == nil {
		t.Fatal("changed worker skipped drain")
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(objects[2]), &rbacv1.RoleBinding{}); err == nil {
		t.Fatal("worker can still create requests during drain")
	}
	var live appsv1.StatefulSet
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(workload), &live); err != nil {
		t.Fatal(err)
	}
	if *live.Spec.Replicas != 0 {
		t.Fatal("superseded worker was not scaled down")
	}
	if err := retireChangedIngestion(t.Context(), cl, k, desired); err == nil {
		t.Fatal("remaining Pod ignored")
	}
	if err := cl.Delete(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if err := retireChangedIngestion(t.Context(), cl, k, desired); err != nil {
		t.Fatal(err)
	}
}

func TestForeignBindingDoesNotPreventOwnedWorkerStop(t *testing.T) {
	k, c := ingestionFixture()
	objects, workload, err := renderIngestionWorker(k, c)
	if err != nil {
		t.Fatal(err)
	}
	binding := objects[2].(*rbacv1.RoleBinding)
	binding.Labels[knowledgeOwner] = "foreign"
	cl := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(append(objects, workload)...).Build()
	c.Ingestion[0].GatewayTokenSecret = "new-reference"
	_, desired, err := renderIngestionWorker(k, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := retireChangedIngestion(t.Context(), cl, k, desired); err == nil {
		t.Fatal("foreign binding was accepted")
	}
	var live appsv1.StatefulSet
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(workload), &live); err != nil {
		t.Fatal(err)
	}
	if *live.Spec.Replicas != 0 {
		t.Fatal("foreign binding prevented owned worker scale-down")
	}
	if _, err := stopIngestionWorker(t.Context(), cl, k); err == nil {
		t.Fatal("foreign binding conflict disappeared")
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(binding), &rbacv1.RoleBinding{}); err != nil {
		t.Fatal("foreign binding was deleted", err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(workload), &appsv1.StatefulSet{}); err == nil {
		t.Fatal("owned workload not stopped")
	}
}
