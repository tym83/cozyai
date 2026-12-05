package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	corev1 "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/aisystem"
	"github.com/tym83/cozyai/internal/enterprise"
	"github.com/tym83/cozyai/internal/mrm"
)

// Real API round trips join the reconciler, persisted condition, promotion
// consumer and exports. Evaluation scores are explicit fixtures, not model runs.
func TestBankControlsAPI(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("real Kubernetes API runs in CI")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd"}, ErrorIfCRDPathMissing: true}
	// API-compatible fixture for the read-only AEP consumer, not an AEP controller.
	preserve := true
	env.CRDs = []*apiext.CustomResourceDefinition{{ObjectMeta: metav1.ObjectMeta{Name: "changerequests.aep.aenix.io"}, Spec: apiext.CustomResourceDefinitionSpec{Group: "aep.aenix.io", Scope: apiext.NamespaceScoped, Names: apiext.CustomResourceDefinitionNames{Plural: "changerequests", Singular: "changerequest", Kind: "ChangeRequest", ListKind: "ChangeRequestList"}, Versions: []apiext.CustomResourceDefinitionVersion{{Name: "v1alpha1", Served: true, Storage: true, Schema: &apiext.CustomResourceValidation{OpenAPIV3Schema: &apiext.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}}, Subresources: &apiext.CustomResourceSubresources{Status: &apiext.CustomResourceSubresourceStatus{}}}}}}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, rbac.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	ns := "tenant-bank-prod"
	must(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	now := time.Now().UTC().Truncate(time.Second)
	digest := "sha256:" + strings.Repeat("a", 64)
	expiry := metav1.NewTime(now.Add(time.Hour))
	s := &api.AISystem{ObjectMeta: metav1.ObjectMeta{Name: "credit", Namespace: ns}, Spec: api.AISystemSpec{Purpose: "credit", Owner: "bank", Role: "deployer", RiskClass: "high", ModelRisk: &api.ModelRisk{Tier: 1, Developer: "developer", Validator: "validator", Digest: digest, ValidationStatus: "Pending", ReportReference: "https://evidence.example/credit", ValidUntil: &expiry}}}
	must(c.Create(ctx, s))
	inv := aisystem.InventoryReconciler{Client: c}
	reconcileInventory := func() {
		t.Helper()
		result, err := inv.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)})
		must(err)
		if result.RequeueAfter > time.Minute {
			t.Fatal("validation refresh exceeds 60s")
		}
		must(c.Get(ctx, client.ObjectKeyFromObject(s), s))
	}
	reconcileInventory()
	if mrm.CheckPromotion(s, digest, now) == nil {
		t.Fatal("pending validation accepted")
	}
	s.Spec.ModelRisk.ValidationStatus = "Approved"
	must(c.Update(ctx, s))
	must(c.Get(ctx, client.ObjectKeyFromObject(s), s))
	if mrm.CheckPromotion(s, digest, now) == nil {
		t.Fatal("stale generation accepted")
	}
	reconcileInventory()
	must(mrm.CheckPromotion(s, digest, now))
	if mrm.CheckPromotion(s, digest, expiry.Time) == nil {
		t.Fatal("expired validation accepted")
	}
	if mrm.CheckPromotion(s, "sha256:"+strings.Repeat("b", 64), now) == nil {
		t.Fatal("wrong digest accepted")
	}

	ep := &api.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "credit", Namespace: ns, Labels: map[string]string{api.LabelAISystem: s.Name}}, Spec: api.InferenceEndpointSpec{CPU: &api.CPURequest{}, Scaling: api.Scaling{MaxReplicas: 1}, Revisions: []api.EndpointRevision{{Name: "stable", Model: api.ModelReference{Name: "credit"}, Digest: digest, Weight: 100}}}}
	must(c.Create(ctx, ep))
	spec := api.EvaluationSpec{AISystem: s.Name, Endpoint: ep.Name, Revision: "stable", Digest: digest, GatewayURL: "https://gateway.example", BucketEndpoint: "https://bucket.example", Credentials: "probe", Suite: api.EvaluationSuite{Kind: "monitoring", Bucket: "fixtures", Key: "credit.json", VersionID: "1", SHA256: strings.Repeat("b", 64)}}
	e := &api.Evaluation{ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: ns}, Spec: spec}
	must(c.Create(ctx, e))
	completed := metav1.NewTime(now)
	e.Status = api.EvaluationStatus{Phase: "Complete", CompletedAt: &completed, Scores: map[string]float64{"drift": .1, "quality": .9, "failure_rate": .01}}
	must(c.Status().Update(ctx, e))
	schedule := &api.EvaluationSchedule{ObjectMeta: metav1.ObjectMeta{Name: "credit", Namespace: ns}, Spec: api.EvaluationScheduleSpec{Organization: "bank", Template: spec, Interval: metav1.Duration{Duration: time.Minute}, Monitoring: &api.MonitoringThresholds{MaxDrift: .1, MinQuality: .9, MaxFailureRate: .01, MaxAgeSeconds: 300}}}
	must(c.Create(ctx, schedule))
	schedule.Status = api.EvaluationScheduleStatus{LastEvaluation: e.Name, LastScheduledAt: &completed}
	must(c.Status().Update(ctx, schedule))
	scheduler := aisystem.ScheduleReconciler{Client: c, Now: func() time.Time { return now }}
	checkHealth := func(want bool) {
		t.Helper()
		_, err := scheduler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(schedule)})
		must(err)
		must(c.Get(ctx, client.ObjectKeyFromObject(schedule), schedule))
		condition := meta.FindStatusCondition(schedule.Status.Conditions, "MonitoringHealthy")
		if condition == nil || (condition.Status == metav1.ConditionTrue) != want || condition.ObservedGeneration != schedule.Generation {
			t.Fatalf("unexpected health: %+v", condition)
		}
	}
	checkHealth(true)
	for metric, score := range map[string]float64{"drift": .10001, "quality": .89999, "failure_rate": .01001} {
		original := e.Status.Scores[metric]
		e.Status.Scores[metric] = score
		must(c.Status().Update(ctx, e))
		checkHealth(false)
		e.Status.Scores[metric] = original
		must(c.Status().Update(ctx, e))
		checkHealth(true)
	}
	now = now.Add(301 * time.Second)
	checkHealth(false)
	inventory, err := enterprise.Discover(ctx, c, ns)
	must(err)
	if len(inventory.Systems) != 1 || len(inventory.Systems[0].Status.Relationships) != 1 || len(inventory.Systems[0].Status.Evaluations) != 2 {
		t.Fatalf("incomplete API inventory: %+v", inventory)
	}
	mapping := enterprise.RMF(inventory.Systems)
	if len(mapping) != 4 {
		t.Fatalf("expected four RMF functions: %+v", mapping)
	}
	role := &rbac.Role{ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: ns}, Rules: []rbac.PolicyRule{{APIGroups: []string{api.GroupVersion.Group}, Resources: []string{"aisystems"}, Verbs: []string{"get", "list"}}}}
	must(c.Create(ctx, role))
	binding := &rbac.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: ns}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: role.Name}, Subjects: []rbac.Subject{{Kind: "User", Name: "auditor", APIGroup: rbac.GroupName}}}
	must(c.Create(ctx, binding))
	grants, err := enterprise.AccessReview(ctx, c, ns)
	must(err)
	found := false
	for _, grant := range grants {
		if grant.Binding == ns+"/reader" && grant.Subject.Name == "auditor" && len(grant.Rules) == 1 {
			found = true
		}
	}
	if !found {
		t.Fatal("access review omitted API grant")
	}

	// A separate auditor can read evidence but cannot write ChangeRequests.
	reader := &rbac.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "evidence-reader"}, Rules: []rbac.PolicyRule{{APIGroups: []string{api.GroupVersion.Group, rbac.GroupName, "aep.aenix.io"}, Resources: []string{"*"}, Verbs: []string{"get", "list"}}}}
	must(c.Create(ctx, reader))
	must(c.Create(ctx, &rbac.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "evidence-reader"}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: reader.Name}, Subjects: []rbac.Subject{{Kind: "User", Name: "evidence-auditor", APIGroup: rbac.GroupName}}}))
	user, err := env.AddUser(envtest.User{Name: "evidence-auditor"}, cfg)
	must(err)
	auditor, err := client.New(user.Config(), client.Options{Scheme: scheme})
	must(err)
	must(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-bank"}}))
	change := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "aep.aenix.io/v1alpha1", "kind": "ChangeRequest", "metadata": map[string]any{"name": "promote", "namespace": "tenant-bank"}, "spec": map[string]any{"organization": "bank", "operation": "model-promote", "requester": "developer", "target": map[string]any{"environment": "prod"}, "desired": map[string]any{"digest": digest}}}}
	must(c.Create(ctx, change))
	approved := time.Now().UTC()
	change.Object["status"] = map[string]any{"phase": "Applied", "approvals": []any{map[string]any{"user": "validator", "time": approved.Format(time.RFC3339Nano)}}}
	must(c.Status().Update(ctx, change))
	version := change.GetResourceVersion()
	changes, err := enterprise.ChangeEvidenceForPeriod(ctx, auditor, "bank", approved, approved.Add(time.Hour))
	must(err)
	if len(changes) != 1 || changes[0].UID == "" || changes[0].ResourceVersion != version || changes[0].Requester != "developer" || len(changes[0].Approvals) != 1 || len(changes[0].DesiredSHA256) != 64 {
		t.Fatalf("incomplete change evidence: %+v", changes)
	}
	excluded, err := enterprise.ChangeEvidenceForPeriod(ctx, auditor, "bank", approved.Add(-time.Nanosecond), approved)
	must(err)
	if len(excluded) != 0 {
		t.Fatal("exclusive period end included approval")
	}
	if err := auditor.Update(ctx, change); !apierrors.IsForbidden(err) {
		t.Fatalf("auditor unexpectedly authorized to write: %v", err)
	}
	must(c.Get(ctx, client.ObjectKeyFromObject(change), change))
	if change.GetResourceVersion() != version {
		t.Fatal("export mutated ChangeRequest")
	}
	_, err = enterprise.Discover(ctx, auditor, ns)
	must(err)
	_, err = enterprise.AccessReview(ctx, auditor, ns)
	must(err)
	if dir := os.Getenv("MRM_EVIDENCE_DIR"); dir != "" {
		root, err := os.OpenRoot(os.TempDir())
		must(err)
		defer root.Close()
		relative, err := filepath.Rel(os.TempDir(), dir)
		must(err)
		if !filepath.IsLocal(relative) {
			t.Fatal("MRM_EVIDENCE_DIR must be inside the temporary directory")
		}
		must(root.MkdirAll(relative, 0o755))
		data, err := json.MarshalIndent(map[string]any{"source": "envtest Kubernetes API; fixture evaluation scores and AEP objects", "collectedAt": time.Now().UTC(), "inventory": inventory, "mapping": mapping, "grants": grants, "changes": changes}, "", "  ")
		must(err)
		must(root.WriteFile(filepath.Join(relative, "bank-api.json"), data, 0o644))
	}
}
