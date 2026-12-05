// Package guardrails implements the isolated content inspection service.
package guardrails

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
)

// PolicySource resolves the unique tenant/model inspection policy.
type PolicySource interface {
	Resolve(context.Context, string, string) (ai.AIGuardrails, error)
}

// KubernetesPolicies loads GitOps policy objects from Kubernetes.
type KubernetesPolicies struct{ Reader client.Reader }

// ResolveSnapshot keeps the reference, failure mode and logging mode on one
// generation throughout inspection. A following request loads a fresh snapshot.
func (p KubernetesPolicies) ResolveSnapshot(ctx context.Context, tenant, model string) (ai.AIGuardrails, *ai.AIOrganizationPolicy, error) {
	organization, err := p.OrganizationPolicy(ctx, tenant)
	if err != nil {
		return ai.AIGuardrails{}, nil, err
	}
	guard, err := p.resolveNamed(ctx, tenant, model, organization)
	return guard, organization, err
}

// Resolve rejects missing, ambiguous or invalid policy bindings.
func (p KubernetesPolicies) Resolve(ctx context.Context, tenant, model string) (ai.AIGuardrails, error) {
	guard, _, err := p.ResolveSnapshot(ctx, tenant, model)
	return guard, err
}

func (p KubernetesPolicies) resolveNamed(ctx context.Context, tenant, model string, organization *ai.AIOrganizationPolicy) (ai.AIGuardrails, error) {
	if organization != nil {
		if organization.Spec.Guardrails == nil {
			return ai.AIGuardrails{}, errors.New("organization has no guardrail reference")
		}
		var selected ai.AIGuardrails
		if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: tenant, Name: organization.Spec.Guardrails.Policy}, &selected); err != nil {
			return ai.AIGuardrails{}, err
		}
		if selected.DeletionTimestamp != nil {
			return ai.AIGuardrails{}, errors.New("guardrail deleting")
		}
		return selected, nil
	}
	var list ai.AIGuardrailsList
	if tenant == "" || model == "" {
		return ai.AIGuardrails{}, errors.New("missing policy identity")
	}
	if err := p.Reader.List(ctx, &list, client.InNamespace(tenant)); err != nil {
		return ai.AIGuardrails{}, err
	}
	var matches []ai.AIGuardrails
	for _, item := range list.Items {
		if item.Spec.Model == model && item.DeletionTimestamp == nil {
			matches = append(matches, item)
		}
	}
	if len(matches) != 1 {
		return ai.AIGuardrails{}, errors.New("policy missing or ambiguous")
	}
	picked := matches[0]
	if picked.Spec.Tier != "prod" && picked.Spec.Tier != tierNonprod {
		return ai.AIGuardrails{}, errors.New("invalid policy tier")
	}
	return picked, nil
}

const (
	tierNonprod = "nonprod"
	actionAllow = "allow"
)

// OrganizationPolicy reads the organization policy independently of the model
// binding, so a named organization policy is authoritative for every route.
func (p KubernetesPolicies) OrganizationPolicy(ctx context.Context, tenant string) (*ai.AIOrganizationPolicy, error) {
	var organization ai.AIOrganizationPolicy
	err := p.Reader.Get(ctx, client.ObjectKey{Namespace: tenant, Name: "default"}, &organization)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if organization.DeletionTimestamp != nil {
		return nil, errors.New("organization policy deleting")
	}
	return &organization, nil
}

// KubernetesReadQPS bounds direct policy reads to 20 requests/s with a burst of 40 per
// service replica. The load gate uses these same production client settings.
const KubernetesReadQPS float32 = 20

// KubernetesReadBurst allows short bursts of direct policy reads.
const KubernetesReadBurst = 40
