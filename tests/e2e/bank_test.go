package e2e

import (
	"os"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/aisystem"
	"github.com/tym83/cozyai/internal/enterprise"
	"github.com/tym83/cozyai/internal/mrm"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Real API round trips join the reconciler, persisted condition, promotion
// consumer and exports. Evaluation scores are explicit fixtures, not model runs.
func TestBankControlsAPI(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("real Kubernetes API runs in CI")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd"}, ErrorIfCRDPathMissing: true}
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
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, core.AddToScheme, rbac.AddToScheme} {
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
	must(c.Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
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
}
