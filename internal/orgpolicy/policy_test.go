package orgpolicy

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/store"
)

func fixture(t *testing.T) (*Evaluator, *ai.AIOrganizationPolicy, *ai.Model, routing.Target, store.APIKey, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	p := &ai.AIOrganizationPolicy{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant-a-prod", Generation: 1}, Spec: ai.AIOrganizationPolicySpec{AllowedModels: ai.OrganizationModels{Names: []string{"m"}}, ModelRequirements: ai.OrganizationModelRequirements{RequireApproved: true, RequireSigned: true, MaxRiskClass: "limited"}, ContentLogging: "off"}}
	m := &ai.Model{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: p.Namespace, Generation: 1, Labels: map[string]string{RiskLabel: "limited"}}, Status: ai.ModelStatus{Phase: ai.ModelReady, Digest: "sha256:one", ObservedGeneration: 1, ApprovedBy: "approval", SignedBy: "signer", Conditions: []metav1.Condition{{Type: "Approved", Status: metav1.ConditionTrue, ObservedGeneration: 1}, {Type: ai.ConditionSignatureVerified, Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}
	approval := &ai.ModelApproval{ObjectMeta: metav1.ObjectMeta{Name: "approval", Namespace: p.Namespace}, Spec: ai.ModelApprovalSpec{Model: ai.ModelReference{Name: "m"}, Digest: m.Status.Digest}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(p, m).WithObjects(p, m, approval).Build()
	target := routing.Target{Endpoint: ai.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace}, Spec: ai.InferenceEndpointSpec{Revisions: []ai.EndpointRevision{{Name: "r", Model: ai.ModelReference{Name: "m"}, Weight: 100}}}}}
	return &Evaluator{Reader: cl}, p, m, target, store.APIKey{Tenant: p.Namespace}, cl
}

func TestAdmission(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*ai.AIOrganizationPolicy, *ai.Model)
		denied bool
	}{
		{"valid", func(*ai.AIOrganizationPolicy, *ai.Model) {}, false},
		{"empty allowlist", func(p *ai.AIOrganizationPolicy, _ *ai.Model) { p.Spec.AllowedModels.Names = nil }, true},
		{"selector", func(p *ai.AIOrganizationPolicy, _ *ai.Model) {
			p.Spec.AllowedModels.Names = nil
			p.Spec.AllowedModels.Selectors = []metav1.LabelSelector{{MatchLabels: map[string]string{RiskLabel: "limited"}}}
		}, false},
		{"unsigned", func(_ *ai.AIOrganizationPolicy, m *ai.Model) { m.Status.SignedBy = "" }, true},
		{"unapproved", func(_ *ai.AIOrganizationPolicy, m *ai.Model) { m.Status.ApprovedBy = "" }, true},
		{"stale evidence", func(_ *ai.AIOrganizationPolicy, m *ai.Model) { m.Generation++ }, true},
		{"high risk", func(_ *ai.AIOrganizationPolicy, m *ai.Model) { m.Labels[RiskLabel] = "high" }, true},
		{"unknown risk", func(_ *ai.AIOrganizationPolicy, m *ai.Model) { delete(m.Labels, RiskLabel) }, true},
		{"dedicated", func(p *ai.AIOrganizationPolicy, _ *ai.Model) { p.Spec.DedicatedGateway = true }, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			e, p, m, target, k, cl := fixture(t)
			test.change(p, m)
			if err := cl.Update(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			status := m.Status
			if err := cl.Update(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			m.Status = status
			if err := cl.Status().Update(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			err := e.Check(t.Context(), k, "alias", target)
			if (err != nil) != test.denied {
				t.Fatalf("denied=%v error=%v", test.denied, err)
			}
		})
	}
}

func TestHotReloadAndAcknowledgement(t *testing.T) {
	e, p, _, target, k, cl := fixture(t)
	if err := e.Acknowledge(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(p), p); err != nil {
		t.Fatal(err)
	}
	if !meta.IsStatusConditionTrue(p.Status.Conditions, "Enforced") || p.Status.ObservedGeneration != 1 {
		t.Fatal(p.Status)
	}
	p.Generation = 2
	p.Spec.AllowedModels.Names = nil
	if err := cl.Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if e.Check(t.Context(), k, "alias", target) == nil {
		t.Fatal("tightening was not hot loaded")
	}
	if p.Status.ObservedGeneration == p.Generation {
		t.Fatal("spec write acknowledged itself")
	}
	if err := e.Acknowledge(t.Context(), cl); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(p), p); err != nil {
		t.Fatal(err)
	}
	if p.Status.ObservedGeneration != 2 {
		t.Fatal(p.Status)
	}
	if err := cl.Delete(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if e.Check(t.Context(), k, "alias", target) == nil {
		t.Fatal("deleted enterprise policy allowed request")
	}
}

func TestApprovalRevocationExpiryAndMirrors(t *testing.T) {
	e, p, _, target, k, cl := fixture(t)
	var approval ai.ModelApproval
	if err := cl.Get(t.Context(), client.ObjectKey{Namespace: p.Namespace, Name: "approval"}, &approval); err != nil {
		t.Fatal(err)
	}
	expiry := metav1.NewTime(time.Now().Add(-time.Second))
	approval.Spec.ExpiresAt = &expiry
	if err := cl.Update(t.Context(), &approval); err != nil {
		t.Fatal(err)
	}
	if e.Check(t.Context(), k, "alias", target) == nil {
		t.Fatal("expired approval admitted")
	}
	approval.Spec.ExpiresAt = nil
	_ = cl.Update(t.Context(), &approval)
	target.Endpoint.Spec.Revisions = append(target.Endpoint.Spec.Revisions, ai.EndpointRevision{Name: "mirror", Mirror: true, Model: ai.ModelReference{Name: "missing"}})
	if e.Check(t.Context(), k, "alias", target) == nil {
		t.Fatal("unchecked mirror admitted")
	}
}

func TestExternalClassificationAndDedicatedIsolation(t *testing.T) {
	e, p, _, _, k, cl := fixture(t)
	p.Spec.ModelRequirements.MaxRiskClass = "high"
	p.Spec.ModelRequirements.RequireApproved = false
	p.Spec.ModelRequirements.RequireSigned = false
	p.Spec.ExternalProviders = []ai.OrganizationExternalProvider{{Name: "vendor", MaxDataClassification: "internal"}}
	_ = cl.Update(t.Context(), p)
	target := routing.Target{External: true, Endpoint: ai.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "vendor"}}}
	if e.Check(t.Context(), k, "m", target) == nil {
		t.Fatal("unclassified request escaped")
	}
	system := &ai.AISystem{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: p.Namespace, Labels: map[string]string{ClassificationLabel: "internal"}}}
	_ = cl.Create(t.Context(), system)
	k.AISystem = "app"
	if err := e.Check(t.Context(), k, "m", target); err != nil {
		t.Fatal(err)
	}
	e.Tenant = "tenant-b-prod"
	if e.Check(t.Context(), k, "m", target) == nil {
		t.Fatal("foreign tenant admitted")
	}
}
