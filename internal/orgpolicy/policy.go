// Package orgpolicy evaluates organization admission from Kubernetes state.
package orgpolicy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/store"
)

// RiskLabel records the trusted catalog risk classification.
const RiskLabel = "ai.aenix.io/risk-class"

// ClassificationLabel records the AISystem data classification.
const ClassificationLabel = "ai.aenix.io/data-classification"

// Evaluator uses a direct reader: admission never authorizes from a stale watch.
// Tenant confines a dedicated gateway; empty means the shared gateway.
type Evaluator struct {
	Reader            client.Reader
	Tenant            string
	Issuance          bool
	GuardrailsEnabled bool
	RuntimeCheck      func(context.Context, *ai.AIOrganizationPolicy) error
}

func unavailable() *apierr.Error {
	return apierr.New(503, "organization_policy_unavailable", "organization policy is unavailable")
}

func denied(code string) *apierr.Error {
	return apierr.New(403, code, "organization policy denies this request")
}

// Load reads and validates the current organization policy and its dependencies.
func (e *Evaluator) Load(ctx context.Context, tenant string) (*ai.AIOrganizationPolicy, error) {
	if e.Tenant != "" && tenant != e.Tenant {
		return nil, denied("organization_gateway_mismatch")
	}
	var p ai.AIOrganizationPolicy
	err := e.Reader.Get(ctx, client.ObjectKey{Namespace: tenant, Name: "default"}, &p)
	if apierrors.IsNotFound(err) {
		// Enterprise tier namespaces cannot silently fall back to cloud defaults.
		if strings.HasSuffix(tenant, "-prod") || strings.HasSuffix(tenant, "-nonprod") || e.Tenant != "" {
			return nil, unavailable()
		}
		return nil, nil
	}
	if err != nil || p.DeletionTimestamp != nil {
		return nil, unavailable()
	}
	if !e.Issuance && p.Spec.DedicatedGateway != (e.Tenant != "") {
		return nil, denied("organization_gateway_mismatch")
	}
	if err := e.guardrails(ctx, &p); err != nil {
		return nil, err
	}

	return &p, nil
}

func (e *Evaluator) guardrails(ctx context.Context, p *ai.AIOrganizationPolicy) error {
	if p.Spec.Guardrails == nil {
		if p.Spec.ContentLogging != "off" {
			return unavailable()
		}
		return nil
	}
	if !e.GuardrailsEnabled && !e.Issuance {
		return unavailable()
	}
	var guard ai.AIGuardrails
	if e.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: p.Spec.Guardrails.Policy}, &guard) != nil || guard.DeletionTimestamp != nil {
		return unavailable()
	}
	var system ai.AISystem
	if e.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: guard.Spec.AISystem}, &system) != nil || system.DeletionTimestamp != nil || !slices.Contains(system.Finalizers, "ai.aenix.io/content-key") {
		return unavailable()
	}
	return nil
}

// Check applies the policy to every target that can serve this request.
func (e *Evaluator) Check(ctx context.Context, k store.APIKey, requested string, t routing.Target) error {
	p, err := e.Load(ctx, k.Tenant)
	if err != nil || p == nil {
		return err
	}
	if t.External {
		return e.external(ctx, p, k, requested, t)
	}
	// Check every serving/mirrored revision, and any selected adapter. A routing
	// lottery must never make a disallowed canary or shadow target admissible.
	for _, rev := range t.Endpoint.Spec.Revisions {
		if rev.Weight <= 0 && !rev.Mirror {
			continue
		}
		if err := e.model(ctx, p, t.Endpoint.Namespace, rev.Model, rev.Digest, 0); err != nil {
			return err
		}
	}
	for _, a := range t.Endpoint.Spec.LoRAAdapters {
		if a.Name == requested {
			if err := e.model(ctx, p, t.Endpoint.Namespace, a.Model, "", 0); err != nil {
				return err
			}
		}
	}
	if len(t.Endpoint.Spec.Revisions) == 0 {
		return denied("organization_model_evidence_missing")
	}
	return nil
}

func (e *Evaluator) external(ctx context.Context, p *ai.AIOrganizationPolicy, k store.APIKey, requested string, t routing.Target) error {
	if !slices.Contains(p.Spec.AllowedModels.Names, requested) {
		return denied("organization_model_not_allowed")
	}
	classification := "restricted"
	if k.AISystem != "" {
		var system ai.AISystem
		if err := e.Reader.Get(ctx, client.ObjectKey{Namespace: k.Tenant, Name: k.AISystem}, &system); err != nil {
			return unavailable()
		}
		classification = system.Labels[ClassificationLabel]
	}
	for _, provider := range p.Spec.ExternalProviders {
		if provider.Name == t.Endpoint.Name && rank(classification, classes) >= 0 && rank(classification, classes) <= rank(provider.MaxDataClassification, classes) {
			// External models have no trusted catalog approval/signature/risk evidence.
			if p.Spec.ModelRequirements.RequireApproved || p.Spec.ModelRequirements.RequireSigned || rank(p.Spec.ModelRequirements.MaxRiskClass, risks) < rank("high", risks) {
				return denied("organization_model_evidence_missing")
			}
			return nil
		}
	}
	return denied("organization_external_provider_denied")
}

var (
	risks   = []string{"minimal", "limited", "high", "unacceptable"}
	classes = []string{"public", "internal", "confidential", "restricted"}
)

func rank(v string, values []string) int { return slices.Index(values, v) }
func current(conditions []metav1.Condition, name string, generation int64) bool {
	c := meta.FindStatusCondition(conditions, name)
	return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == generation
}

func allowedModel(p *ai.AIOrganizationPolicy, name string, modelLabels map[string]string) error {
	allowed := slices.Contains(p.Spec.AllowedModels.Names, name)
	for _, selector := range p.Spec.AllowedModels.Selectors {
		sel, err := metav1.LabelSelectorAsSelector(&selector)
		if err != nil {
			return unavailable()
		}
		allowed = allowed || sel.Matches(labels.Set(modelLabels))
	}
	if !allowed {
		return denied("organization_model_not_allowed")
	}
	return nil
}

func (e *Evaluator) model(ctx context.Context, p *ai.AIOrganizationPolicy, ns string, ref ai.ModelReference, digest string, depth int) error {
	if depth > 8 {
		return denied("organization_model_evidence_missing")
	}
	obj, spec, status, err := e.catalogModel(ctx, ns, ref)
	if err != nil {
		return err
	}

	if err := allowedModel(p, ref.Name, obj.GetLabels()); err != nil {
		return err
	}
	if status.ObservedGeneration != obj.GetGeneration() || status.Phase != ai.ModelReady || status.Digest == "" || (digest != "" && digest != status.Digest) {
		return denied("organization_model_evidence_missing")
	}
	req := p.Spec.ModelRequirements
	if req.RequireApproved && (!current(status.Conditions, "Approved", obj.GetGeneration()) || status.ApprovedBy == "") {
		return denied("organization_model_not_approved")
	}
	if req.RequireApproved {
		if err := e.approved(ctx, ns, ref, status); err != nil {
			return err
		}
	}

	if req.RequireSigned && (!current(status.Conditions, ai.ConditionSignatureVerified, obj.GetGeneration()) || status.SignedBy == "") {
		return denied("organization_model_not_signed")
	}
	risk := rank(obj.GetLabels()[RiskLabel], risks)
	if risk < 0 || risk > rank(req.MaxRiskClass, risks) {
		return denied("organization_model_risk_exceeded")
	}
	if spec.BaseModel != nil {
		return e.model(ctx, p, ns, *spec.BaseModel, "", depth+1)
	}
	return nil
}

func (e *Evaluator) catalogModel(ctx context.Context, ns string, ref ai.ModelReference) (metav1.Object, ai.ModelSpec, ai.ModelStatus, error) {
	var obj metav1.Object
	var spec ai.ModelSpec
	var status ai.ModelStatus
	if ref.Kind == "ClusterModel" {
		var m ai.ClusterModel
		if e.Reader.Get(ctx, client.ObjectKey{Name: ref.Name}, &m) != nil {
			return nil, spec, status, unavailable()
		}
		obj = &m
		spec = m.Spec
		status = m.Status
	} else {
		var m ai.Model
		if e.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, &m) != nil {
			return nil, spec, status, unavailable()
		}
		obj = &m
		spec = m.Spec
		status = m.Status
	}
	return obj, spec, status, nil
}

func modelKind(kind string) string {
	if kind == "" {
		return "Model"
	}
	return kind
}

func (e *Evaluator) approved(ctx context.Context, ns string, ref ai.ModelReference, status ai.ModelStatus) error {
	var approvals ai.ModelApprovalList
	if e.Reader.List(ctx, &approvals, client.InNamespace(ns)) != nil {
		return unavailable()
	}
	for _, a := range approvals.Items {
		if a.Name == status.ApprovedBy && a.DeletionTimestamp == nil && modelKind(a.Spec.Model.Kind) == modelKind(ref.Kind) && a.Spec.Model.Name == ref.Name && a.Spec.Digest == status.Digest && (a.Spec.ExpiresAt == nil || a.Spec.ExpiresAt.After(time.Now())) {
			return nil
		}
	}
	return denied("organization_model_not_approved")
}

// ValidateKey requires an explicit, resolvable allowlist under a policy. Every
// invocation is still checked, so later tightening also confines existing keys.
func (e *Evaluator) ValidateKey(ctx context.Context, tenant string, s ai.APIKeySpec, router *routing.Router) error {
	p, err := e.Load(ctx, tenant)
	if err != nil || p == nil {
		return err
	}
	if len(s.AllowedModels) == 0 {
		return denied("organization_key_models_required")
	}
	k := store.APIKey{Tenant: tenant, AISystem: s.AISystem, AllowedModels: s.AllowedModels}
	for _, name := range s.AllowedModels {
		t, err := router.Resolve(ctx, k, name)
		if err != nil {
			return fmt.Errorf("resolve key model: %w", err)
		}
		if err = e.Check(ctx, k, name, t); err != nil {
			return err
		}
	}
	return nil
}
