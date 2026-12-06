package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/tym83/cozyai/internal/workload"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/tym83/cozyai/internal/workbench/parser"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workbench/worker"
)

func ingestionFixture() (*api.AIKnowledgeBase, KnowledgeRuntime) {
	k, c := knowledgeFixture(), runtimeFixture()
	k.Spec.Sources = []api.KnowledgeSource{{Name: "policies", Kind: "s3", URI: "s3://organization/policies/", CredentialsSecretName: "source-identities"}}
	c.Ingestion = []IngestionRuntime{{KnowledgeName: k.Name, KnowledgeUID: string(k.UID), DatabaseSecret: "database", GatewayTokenSecret: "ingestion-gateway", ParserImage: "example/parser@sha256:" + strings.Repeat("b", 64), RuntimeClass: "gvisor", EncryptedStorageClass: "encrypted", Sources: []IngestionSource{{CredentialsSecretName: k.Spec.Sources[0].CredentialsSecretName, Source: worker.Source{Name: "policies", Kind: "s3", Endpoint: "https://s3.example", Region: "region", Bucket: "organization", Prefix: "policies/", Groups: []string{"/bank/risk"}}}}}}
	return k, c
}

func TestIngestionProviderBinding(t *testing.T) {
	k, c := ingestionFixture()
	config, err := ingestionConfig(k, c)
	if err != nil {
		t.Fatal(err)
	}
	if config.Tenant != k.Namespace || config.KnowledgeUID != string(k.UID) || config.Collection != knowledgeName(k) || config.SyncSeconds != 300 || config.ChunkCharacters != 1024 {
		t.Fatal("projection lost identity or defaults")
	}
	for _, tc := range []struct {
		name   string
		change func(*api.AIKnowledgeBase, *KnowledgeRuntime)
	}{
		{"recreated knowledge", func(k *api.AIKnowledgeBase, _ *KnowledgeRuntime) { k.UID = "new-incarnation" }},
		{"different knowledge", func(k *api.AIKnowledgeBase, _ *KnowledgeRuntime) { k.Name = "other" }},
		{"source credentials", func(k *api.AIKnowledgeBase, _ *KnowledgeRuntime) { k.Spec.Sources[0].CredentialsSecretName = "admin" }},
		{"bucket", func(k *api.AIKnowledgeBase, _ *KnowledgeRuntime) { k.Spec.Sources[0].URI = "s3://other/policies/" }},
		{"prefix", func(k *api.AIKnowledgeBase, _ *KnowledgeRuntime) { k.Spec.Sources[0].URI = "s3://organization/" }},
		{"kind", func(k *api.AIKnowledgeBase, _ *KnowledgeRuntime) { k.Spec.Sources[0].Kind = "confluence" }},
		{"extra source", func(k *api.AIKnowledgeBase, _ *KnowledgeRuntime) {
			k.Spec.Sources = append(k.Spec.Sources, k.Spec.Sources[0])
		}},
		{"duplicate approval", func(_ *api.AIKnowledgeBase, c *KnowledgeRuntime) { c.Ingestion = append(c.Ingestion, c.Ingestion[0]) }},
		{"missing approval", func(_ *api.AIKnowledgeBase, c *KnowledgeRuntime) { c.Ingestion = nil }},
		{"mutable image", func(_ *api.AIKnowledgeBase, c *KnowledgeRuntime) { c.Ingestion[0].ParserImage = "latest" }},
		{"relative group", func(_ *api.AIKnowledgeBase, c *KnowledgeRuntime) {
			c.Ingestion[0].Sources[0].Source.Groups = []string{"risk"}
		}},
		{"database reference", func(_ *api.AIKnowledgeBase, c *KnowledgeRuntime) { c.Ingestion[0].DatabaseSecret = "../secret" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, c := ingestionFixture()
			tc.change(k, &c)
			if _, err := ingestionConfig(k, c); err == nil {
				t.Fatal("unauthorized source binding accepted")
			}
		})
	}
}

func TestUploadRequiresMatchingProviderBinding(t *testing.T) {
	k, c := ingestionFixture()
	k.Spec.Sources[0].Kind = "upload"
	if _, err := ingestionConfig(k, c); err == nil {
		t.Fatal("source kind changed without provider authorization")
	}
	c.Ingestion[0].Sources[0].Source.Kind = "upload"
	config, err := ingestionConfig(k, c)
	if err != nil || config.Sources[0].Kind != "upload" {
		t.Fatal("authorized upload source rejected", err)
	}
}

func TestConfluenceRequiresExactSpaceBinding(t *testing.T) {
	k, c := ingestionFixture()
	source := &c.Ingestion[0].Sources[0].Source
	source.Kind, source.Endpoint, source.SpaceID = "confluence", "https://wiki.example", "7"
	source.Bucket, source.Region, source.Prefix = "", "", ""
	k.Spec.Sources[0].Kind = "confluence"
	k.Spec.Sources[0].URI = "https://wiki.example/wiki/api/v2/spaces/7"
	if _, err := ingestionConfig(k, c); err != nil {
		t.Fatal(err)
	}
	k.Spec.Sources[0].URI = "https://wiki.example/wiki/api/v2/spaces/8"
	if _, err := ingestionConfig(k, c); err == nil {
		t.Fatal("unapproved space accepted")
	}
}

func TestMigrationPlanCredentialsAndRevision(t *testing.T) {
	k, c := ingestionFixture()
	cm, job, err := renderIngestionMigration(k, c)
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if *pod.AutomountServiceAccountToken || len(pod.Containers) != 1 || len(pod.Volumes) != 2 || !*cm.Immutable || job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds > 300 {
		t.Fatal("unbounded migration privileges")
	}
	projected := pod.Volumes[1].Projected
	if projected == nil || len(projected.Sources) != 2 || projected.Sources[0].Secret.Name != c.Ingestion[0].DatabaseSecret || projected.Sources[1].Secret.Name != c.TrustBundleSecret {
		t.Fatal("unexpected migration credential projection")
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{c.Ingestion[0].GatewayTokenSecret, c.Ingestion[0].Sources[0].CredentialsSecretName, c.WriteKeySecret, c.ReadKeySecret, c.AuditTokenSecret, c.ClientTLSSecret} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatal("unrelated credential reached migration")
		}
	}
	original := cm.Name
	c.Ingestion[0].DatabaseSecret = "rotated-database"
	changed, _, err := renderIngestionMigration(k, c)
	if err != nil || changed.Name == original {
		t.Fatal("credential reference change reused immutable migration", err)
	}
	k.Spec.Sources[0].URI = "s3://organization/secret/"
	if _, _, err := renderIngestionMigration(k, c); err == nil {
		t.Fatal("unauthorized source rendered")
	}
}

func TestMigrationCompletionGate(t *testing.T) {
	k, c := ingestionFixture()
	_, desired, err := renderIngestionMigration(k, c)
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&batchv1.Job{}).Build()
	for range 2 {
		if ready, err := ensureIngestionMigration(t.Context(), cl, desired); err != nil || ready {
			t.Fatal("migration ready before completion", err)
		}
	}
	var live batchv1.Job
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(desired), &live); err != nil {
		t.Fatal(err)
	}
	live.Status.Succeeded = 1
	if err := cl.Status().Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	if ready, err := ensureIngestionMigration(t.Context(), cl, desired); err != nil || ready {
		t.Fatal("succeeded count bypassed JobComplete", err)
	}
	live.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := cl.Status().Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	if ready, err := ensureIngestionMigration(t.Context(), cl, desired); err != nil || !ready {
		t.Fatal("completed migration rejected", err)
	}
	live.Status.Conditions = append(live.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue})
	if err := cl.Status().Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	if ready, err := ensureIngestionMigration(t.Context(), cl, desired); err == nil || ready {
		t.Fatal("failed migration accepted")
	}
}

func TestIngestionReconciliationOrderAndWithdrawal(t *testing.T) {
	k, c := ingestionFixture()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, rbacv1.AddToScheme, admissionv1.AddToScheme, authenticationv1.AddToScheme, coordinationv1.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme, batchv1.AddToScheme, netv1.AddToScheme, policyv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	provider := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: RuntimeConfigName, Namespace: "cozy-ai"}, Data: map[string]string{k.Namespace + ".json": string(data)}}
	management := fake.NewClientBuilder().WithScheme(scheme).WithObjects(k, provider).WithStatusSubresource(k).Build()
	remote := ingestionAdmissionClient(t, scheme, k, c)
	resolver := workload.NewFake()
	resolver.Add(k.Namespace, workload.KindAppCluster, remote)
	r := KnowledgeReconciler{Client: management, Resolver: resolver, Namespace: "cozy-ai", Apply: applyIngestionTestObject}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(k)}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	reconcile()
	_, index := renderKnowledge(k, c)
	_, migration, err := renderIngestionMigration(k, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(migration), &batchv1.Job{}); err == nil {
		t.Fatal("migration preceded index validation")
	}
	completeIngestionTestJob(t, remote, index)
	reconcile()
	if err := remote.Get(t.Context(), client.ObjectKeyFromObject(migration), &batchv1.Job{}); err != nil {
		t.Fatal("migration not created", err)
	}
	assertIngestionServingCount(t, remote, 0)
	completeIngestionTestJob(t, remote, migration)
	reconcile()
	assertIngestionServingCount(t, remote, 2)
	var current api.AIKnowledgeBase
	if err := management.Get(t.Context(), client.ObjectKeyFromObject(k), &current); err != nil {
		t.Fatal(err)
	}
	if meta.IsStatusConditionTrue(current.Status.Conditions, "Ready") {
		t.Fatal("migration mistaken for completed ingestion")
	}
	testKnowledgeSynchronizationReadiness(t, remote, management, k, reconcile)
	if err := management.Get(t.Context(), client.ObjectKeyFromObject(k), &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Sources[0].CredentialsSecretName = "unauthorized-source"
	if err := management.Update(t.Context(), &current); err != nil {
		t.Fatal(err)
	}
	reconcile()
	assertIngestionServingCount(t, remote, 0)
	if err := management.Get(t.Context(), client.ObjectKeyFromObject(k), &current); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(current.Status.Conditions, "Ready")
	if condition == nil || condition.Reason != "IngestionUnauthorized" {
		t.Fatal("withdrawal was not reported", condition)
	}
}

func applyIngestionTestObject(ctx context.Context, cl client.Client, object client.Object) error {
	old := object.DeepCopyObject().(client.Object)
	if err := cl.Get(ctx, client.ObjectKeyFromObject(object), old); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		return cl.Create(ctx, object)
	}
	object.SetResourceVersion(old.GetResourceVersion())
	return cl.Update(ctx, object)
}

func completeIngestionTestJob(t *testing.T, cl client.Client, job *batchv1.Job) {
	t.Helper()
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(job), job); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := cl.Status().Update(t.Context(), job); err != nil {
		t.Fatal(err)
	}
}

func assertIngestionServingCount(t *testing.T, cl client.Client, expected int) {
	t.Helper()
	var list appsv1.StatefulSetList
	if err := cl.List(t.Context(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != expected {
		t.Fatalf("got %d serving workloads, want %d", len(list.Items), expected)
	}
}

func ingestionAdmissionClient(t *testing.T, scheme *runtime.Scheme, k *api.AIKnowledgeBase, c KnowledgeRuntime) client.Client {
	t.Helper()
	cfg, err := ingestionConfig(k, c)
	if err != nil {
		t.Fatal(err)
	}
	pc := parser.Config{Tenant: k.Namespace, KnowledgeUID: string(k.UID), Image: cfg.ParserImage, RuntimeClass: cfg.RuntimeClass, EncryptedStorageClass: cfg.EncryptedStorageClass}
	p, b, err := parser.RequestAdmission(pc, knowledgeName(k)+"-ingest", "controller")
	if err != nil {
		t.Fatal(err)
	}
	p.Generation = 1
	p.Status = admissionv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 1, TypeChecking: &admissionv1.TypeChecking{}}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(p, b).WithStatusSubresource(&batchv1.Job{}, &appsv1.StatefulSet{}, p).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, object client.Object, opts ...client.CreateOption) error {
		if review, ok := object.(*authenticationv1.SelfSubjectReview); ok {
			review.Status.UserInfo.Username = "controller"
			return nil
		}
		if _, ok := object.(*coordinationv1.Lease); ok {
			options := &client.CreateOptions{}
			for _, opt := range opts {
				opt.ApplyToCreate(options)
			}
			if len(options.DryRun) == 1 && options.DryRun[0] == "All" {
				return apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, object.GetName(), errors.New("ValidatingAdmissionPolicy '"+p.Name+"' denied request: parser request mutation is not authorized"))
			}
		}
		return cl.Create(ctx, object, opts...)
	}}).Build()
}

func TestIngestionWaitsForCheckedRequestAdmission(t *testing.T) {
	k, c := ingestionFixture()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{admissionv1.AddToScheme, authenticationv1.AddToScheme, coordinationv1.AddToScheme, batchv1.AddToScheme, appsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cl := ingestionAdmissionClient(t, scheme, k, c)
	var policies admissionv1.ValidatingAdmissionPolicyList
	if err := cl.List(t.Context(), &policies); err != nil {
		t.Fatal(err)
	}
	policy := &policies.Items[0]
	policy.Status.ObservedGeneration = 0
	if err := cl.Status().Update(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	cfg, err := ingestionConfig(k, c)
	if err != nil {
		t.Fatal(err)
	}
	remote := &workload.Cluster{Kind: workload.KindAppCluster, TenantNamespace: k.Namespace, Client: cl}
	err = syncKnowledgeParser(t.Context(), remote, k, cfg)
	var problem *knowledgeStatusError
	if !errors.As(err, &problem) || problem.reason != "ParserAdmissionPending" {
		t.Fatalf("unchecked policy was not blocked: %v", err)
	}
}

// Exercise real reconciliation: migration and retrieval alone cannot set Ready,
// and a previously successful worker must lose Ready on the next failed probe.
func testKnowledgeSynchronizationReadiness(t *testing.T, remote, management client.Client, k *api.AIKnowledgeBase, reconcile func()) {
	t.Helper()
	setReady := func(name string, count int32) {
		t.Helper()
		var workload appsv1.StatefulSet
		if err := remote.Get(t.Context(), client.ObjectKey{Namespace: k.Namespace, Name: name}, &workload); err != nil {
			t.Fatal(err)
		}
		workload.Status.ObservedGeneration = workload.Generation
		workload.Status.UpdatedReplicas = 2
		workload.Status.ReadyReplicas = count
		workload.Status.CurrentRevision = "current"
		workload.Status.UpdateRevision = "current"
		if err := remote.Status().Update(t.Context(), &workload); err != nil {
			t.Fatal(err)
		}
	}
	setReady(knowledgeName(k), 2)
	for _, count := range []int32{0, 2, 1} {
		setReady(knowledgeName(k)+"-ingest", count)
		reconcile()
		var current api.AIKnowledgeBase
		if err := management.Get(t.Context(), client.ObjectKeyFromObject(k), &current); err != nil {
			t.Fatal(err)
		}
		if meta.IsStatusConditionTrue(current.Status.Conditions, "Ready") != (count == 2) {
			t.Fatal("overall readiness did not follow synchronized worker replicas", current.Status.Conditions)
		}
	}
}

func TestSharePointRequiresExactLibraryBinding(t *testing.T) {
	k, c := ingestionFixture()
	source := &c.Ingestion[0].Sources[0].Source
	source.Kind, source.Endpoint, source.ListID = "sharepoint", "https://sharepoint.example/sites/fixture", "00000000-0000-4000-8000-000000000003"
	source.Bucket, source.Region, source.Prefix = "", "", ""
	k.Spec.Sources[0].Kind = "sharepoint"
	k.Spec.Sources[0].URI = source.Endpoint + "/_api/web/lists(guid'" + source.ListID + "')"
	if _, err := ingestionConfig(k, c); err != nil {
		t.Fatal(err)
	}
	source.ListID = "00000000-0000-4000-8000-000000000004"
	if _, err := ingestionConfig(k, c); err == nil {
		t.Fatal("unapproved library accepted")
	}
}
