package workbench

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
)

func runtimeFixture() KnowledgeRuntime {
	//nolint:gosec // These are Kubernetes Secret resource names, not credential material.
	return KnowledgeRuntime{AuditURL: "https://audit.example/cozyai", AuditTokenSecret: "audit-token", AuditStorageClass: "encrypted", Image: "registry.example/workbench@sha256:" + strings.Repeat("a", 64), GatewayURL: "https://gateway.example/v1", QdrantURL: "https://qdrant.example:6333", IssuerURL: "https://id.example/realms/bank", Audience: "gateway", Group: "bank-users", ReadKeySecret: "qdrant-reader", WriteKeySecret: "qdrant-writer", ServingTLSSecret: "serving-tls", ClientTLSSecret: "client-tls", TrustBundleSecret: "trust", Egress: []api.WorkbenchEgress{{CIDR: "192.0.2.1/32", Port: 443}}}
}

func knowledgeFixture() *api.AIKnowledgeBase {
	return &api.AIKnowledgeBase{ObjectMeta: metav1.ObjectMeta{Name: "policies", Namespace: "tenant-bank", UID: "knowledge-one", Generation: 1}, Spec: api.AIKnowledgeBaseSpec{AISystem: "risk", Dimensions: 1024, EmbeddingModel: "embed", GroundingModel: "judge", AnswerModel: "answer"}}
}

func TestProviderRuntimeValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*KnowledgeRuntime)
	}{
		{"mutable image", func(c *KnowledgeRuntime) { c.Image = "latest" }},
		{"insecure upstream", func(c *KnowledgeRuntime) { c.QdrantURL = "http://qdrant" }},
		{"URL credentials", func(c *KnowledgeRuntime) { c.GatewayURL = "https://token@gateway/v1" }},
		{"shared writer secret", func(c *KnowledgeRuntime) { c.ReadKeySecret = c.WriteKeySecret }},
		{"unbounded egress", func(c *KnowledgeRuntime) { c.Egress[0].CIDR = "0.0.0.0/0" }},
		{"missing audit", func(c *KnowledgeRuntime) { c.AuditURL = "" }},
		{"missing audit storage", func(c *KnowledgeRuntime) { c.AuditStorageClass = "" }},
		{"shared audit credential", func(c *KnowledgeRuntime) { c.AuditTokenSecret = c.WriteKeySecret }},
		{"missing group", func(c *KnowledgeRuntime) { c.Group = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := runtimeFixture()
			tc.mutate(&c)
			b, _ := json.Marshal(c)
			if _, err := parseKnowledgeRuntime(string(b)); err == nil {
				t.Fatal("unsafe provider config accepted")
			}
		})
	}
	c := runtimeFixture()
	b, _ := json.Marshal(c)
	if _, err := parseKnowledgeRuntime(string(b)); err != nil {
		t.Fatal(err)
	}
	if _, err := parseKnowledgeRuntime(string(b) + "{}"); err == nil {
		t.Fatal("trailing config accepted")
	}
}

func TestKnowledgeRenderSeparatesWriter(t *testing.T) {
	k := knowledgeFixture()
	c := runtimeFixture()
	objects, job := renderKnowledge(k, c)
	deployment := objects[4].(*appsv1.StatefulSet)
	b, _ := json.Marshal(deployment)
	if strings.Contains(string(b), c.WriteKeySecret) {
		t.Fatal("writer Secret leaked into retrieval")
	}
	b, _ = json.Marshal(job)
	if !strings.Contains(string(b), c.WriteKeySecret) || strings.Contains(string(b), c.ReadKeySecret) {
		t.Fatal("initializer credentials incorrect")
	}
	if *deployment.Spec.Replicas != 2 || *deployment.Spec.Template.Spec.AutomountServiceAccountToken || *job.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Fatal("unsafe workload defaults")
	}
	if len(deployment.Spec.VolumeClaimTemplates) != 1 || *deployment.Spec.VolumeClaimTemplates[0].Spec.StorageClassName != c.AuditStorageClass || deployment.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted != appsv1.RetainPersistentVolumeClaimRetentionPolicyType || deployment.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled != appsv1.RetainPersistentVolumeClaimRetentionPolicyType {
		t.Fatal("audit spool is not retained per replica")
	}
	if strings.Contains(string(b), c.AuditTokenSecret) {
		t.Fatal("audit token leaked into initializer")
	}
	if deployment.Spec.Template.Spec.Containers[0].ReadinessProbe.Exec == nil {
		t.Fatal("mTLS readiness missing")
	}
	k.UID = "another-uid"
	if knowledgeName(k) == deployment.Name {
		t.Fatal("new knowledge incarnation reused old collection")
	}
}

func TestKnowledgeLifecycle(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = coordinationv1.AddToScheme(scheme)
	_ = admissionv1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = authenticationv1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)
	_ = netv1.AddToScheme(scheme)
	_ = policyv1.AddToScheme(scheme)
	k := knowledgeFixture()
	c := runtimeFixture()
	b, _ := json.Marshal(c)
	provider := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: RuntimeConfigName, Namespace: "cozy-ai"}, Data: map[string]string{k.Namespace + ".json": string(b)}}
	management := fake.NewClientBuilder().WithScheme(scheme).WithObjects(k, provider).WithStatusSubresource(k).Build()
	remote := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&batchv1.Job{}, &appsv1.StatefulSet{}).Build()
	resolver := workload.NewFake()
	resolver.Add(k.Namespace, workload.KindAppCluster, remote)
	apply := func(ctx context.Context, cl client.Client, o client.Object) error {
		old := o.DeepCopyObject().(client.Object)
		err := cl.Get(ctx, client.ObjectKeyFromObject(o), old)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if err != nil {
			return cl.Create(ctx, o)
		}
		o.SetResourceVersion(old.GetResourceVersion())
		return cl.Update(ctx, o)
	}
	r := KnowledgeReconciler{Client: management, Resolver: resolver, Namespace: "cozy-ai", Apply: apply}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(k)}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	// A retained foreign or wrong-class PVC must never be attached.
	for _, foreign := range []bool{true, false} {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metadata(k, "audit-spool-"+knowledgeName(k)+"-0")}
		if foreign {
			pvc.Labels[knowledgeOwner] = "other-uid"
		}
		if err := remote.Create(t.Context(), pvc); err != nil {
			t.Fatal(err)
		}
		reconcile()
		current := &api.AIKnowledgeBase{}
		if err := management.Get(t.Context(), request.NamespacedName, current); err != nil {
			t.Fatal(err)
		}
		condition := meta.FindStatusCondition(current.Status.Conditions, "RetrievalReady")
		expected := "AuditStorageConflict"
		if foreign {
			expected = "OwnershipConflict"
		}
		if condition == nil || condition.Reason != expected {
			t.Fatalf("unexpected spool admission: %#v", condition)
		}
		if err := remote.Delete(t.Context(), pvc); err != nil {
			t.Fatal(err)
		}
	}
	// Migration retires only the previous UID-owned unaudited Deployment.
	legacy := &appsv1.Deployment{ObjectMeta: metadata(k, knowledgeName(k))}
	if err := remote.Create(t.Context(), legacy); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(legacy), &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatal("legacy unaudited deployment survived", err)
	}
	reconcile()
	var deployments appsv1.StatefulSetList
	_ = remote.List(t.Context(), &deployments)
	if len(deployments.Items) != 0 {
		t.Fatal("served before index initialized")
	}
	_, job := renderKnowledge(k, c)
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(job), job); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := remote.Status().Update(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	reconcile()
	var deployment appsv1.StatefulSet
	if err := remote.Get(t.Context(), client.ObjectKey{Name: knowledgeName(k), Namespace: k.Namespace}, &deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status.ObservedGeneration = deployment.Generation
	deployment.Status.UpdatedReplicas = 2
	deployment.Status.ReadyReplicas = 2
	if err := remote.Status().Update(t.Context(), &deployment); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := management.Get(t.Context(), request.NamespacedName, k); err != nil {
		t.Fatal(err)
	}
	if !meta.IsStatusConditionTrue(k.Status.Conditions, "RetrievalReady") || meta.IsStatusConditionTrue(k.Status.Conditions, "Ready") {
		t.Fatal("runtime readiness confused with complete ingestion", k.Status)
	}
	// A provider group change must stop the old serving deployment while the
	// new immutable initializer is pending; old authorization cannot linger.
	c.Group = "replacement-bank-users"
	b, _ = json.Marshal(c)
	provider.Data[k.Namespace+".json"] = string(b)
	if err := management.Update(t.Context(), provider); err != nil {
		t.Fatal(err)
	}
	reconcile()
	_ = remote.List(t.Context(), &deployments)
	if len(deployments.Items) != 0 {
		t.Fatal("old authorization survived provider group change")
	}
	// Revoking provider configuration stops the previously authorized runtime.
	if err := management.Delete(t.Context(), provider); err != nil {
		t.Fatal(err)
	}
	reconcile()
	_ = remote.List(t.Context(), &deployments)
	if len(deployments.Items) != 0 {
		t.Fatal("runtime survived provider authorization removal")
	}
	// Finalization retains the audit volume, including undelivered records.
	spool := &corev1.PersistentVolumeClaim{ObjectMeta: metadata(k, "audit-spool-"+knowledgeName(k)+"-0")}
	if err := remote.Create(t.Context(), spool); err != nil {
		t.Fatal(err)
	}
	// Finalization removes only owned runtime objects, retaining customer data.
	retained := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "customer-data", Namespace: k.Namespace}}
	if err := remote.Create(t.Context(), retained); err != nil {
		t.Fatal(err)
	}
	if err := management.Delete(t.Context(), k); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := management.Get(t.Context(), request.NamespacedName, &api.AIKnowledgeBase{}); err == nil {
		t.Fatal("finalizer did not finish")
	}
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(spool), &corev1.PersistentVolumeClaim{}); err != nil {
		t.Fatal("audit spool was removed", err)
	}
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(retained), &corev1.Secret{}); err != nil {
		t.Fatal("customer secret was removed", err)
	}
}

func TestKnowledgeRejectsComputePlaneAndForeignObjects(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		scheme := runtime.NewScheme()
		_ = api.AddToScheme(scheme)
		_ = corev1.AddToScheme(scheme)
		_ = coordinationv1.AddToScheme(scheme)
		_ = admissionv1.AddToScheme(scheme)
		_ = rbacv1.AddToScheme(scheme)
		_ = authenticationv1.AddToScheme(scheme)
		_ = appsv1.AddToScheme(scheme)
		_ = batchv1.AddToScheme(scheme)
		_ = netv1.AddToScheme(scheme)
		_ = policyv1.AddToScheme(scheme)
		k := knowledgeFixture()
		k.Finalizers = []string{knowledgeFinalizer}
		c := runtimeFixture()
		b, _ := json.Marshal(c)
		provider := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: RuntimeConfigName, Namespace: "cozy-ai"}, Data: map[string]string{k.Namespace + ".json": string(b)}}
		management := fake.NewClientBuilder().WithScheme(scheme).WithObjects(k, provider).WithStatusSubresource(k).Build()
		builder := fake.NewClientBuilder().WithScheme(scheme)
		kind := workload.KindComputePlane
		if foreign {
			kind = workload.KindAppCluster
			builder = builder.WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: knowledgeName(k), Namespace: k.Namespace, Labels: map[string]string{knowledgeOwner: "foreign"}}})
		}
		remote := builder.Build()
		resolver := workload.NewFake()
		resolver.Add(k.Namespace, kind, remote)
		r := KnowledgeReconciler{Client: management, Resolver: resolver, Namespace: "cozy-ai", Apply: func(context.Context, client.Client, client.Object) error { t.Fatal("unsafe write"); return nil }}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(k)}
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if err := management.Get(t.Context(), req.NamespacedName, k); err != nil {
			t.Fatal(err)
		}
		reason := "WrongClusterKind"
		if foreign {
			reason = "OwnershipConflict"
		}
		if got := meta.FindStatusCondition(k.Status.Conditions, "Ready"); got == nil || got.Reason != reason {
			t.Fatal(k.Status)
		}
	}
}
