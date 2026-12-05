// Package guardrails implements the isolated content inspection service.
package guardrails

import (
	"context"
	"errors"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
)

// PolicySource resolves the unique tenant/model inspection policy.
type PolicySource interface {
	Resolve(context.Context, string, string) (ai.AIGuardrails, error)
}

// KubernetesPolicies loads GitOps policy objects from Kubernetes.
type KubernetesPolicies struct{ Reader client.Reader }

// Resolve rejects missing, ambiguous or invalid policy bindings.
func (p KubernetesPolicies) Resolve(ctx context.Context, tenant, model string) (ai.AIGuardrails, error) {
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
