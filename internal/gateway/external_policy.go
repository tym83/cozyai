package gateway

import (
	"context"
	"fmt"
	"slices"
	"time"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/limits"
	"github.com/tym83/cozyai/internal/store"
	"k8s.io/apimachinery/pkg/types"
)

type externalHistory interface {
	ExternalSpend(context.Context, []string, string, string, time.Time) (string, error)
}

// ExternalLimits adds operator-owned organization/provider caps to the same
// key and tenant admission entities used by internal inference.
func (p *Policy) ExternalLimits(ctx context.Context, k store.APIKey, provider, model string) ([]limits.Limit, Price, string, error) {
	ls, price, err := p.forModel(ctx, k, model, provider)
	if err != nil {
		return nil, price, "", err
	}
	var tenant ai.UsagePolicy
	if err = p.Client.Get(ctx, types.NamespacedName{Namespace: k.Tenant, Name: "default"}, &tenant); err != nil {
		return nil, price, "", err
	}
	if tenant.ResourceVersion != price.policyVersion {
		return nil, price, "", apierr.New(503, apierr.CodeUnavailable, "usage policy changed during admission")
	}
	org := tenant.Spec.Organization
	policies := []ai.UsagePolicy{tenant}
	scopes := [][]string{{k.Tenant}}
	if org != "" {
		root := "tenant-" + org
		scope := []string{root, root + "-prod", root + "-nonprod"}
		if !slices.Contains(scope, k.Tenant) {
			return nil, price, "", fmt.Errorf("invalid organization namespace")
		}
		if k.Tenant != root {
			var parent ai.UsagePolicy
			if err = p.Client.Get(ctx, types.NamespacedName{Namespace: root, Name: "default"}, &parent); err != nil {
				return nil, price, "", err
			}
			if parent.Spec.Organization != org || parent.Spec.Currency != tenant.Spec.Currency {
				return nil, price, "", fmt.Errorf("organization policy mismatch")
			}
			policies = append(policies, parent)
			scopes = append(scopes, scope)
		} else {
			scopes[0] = scope
		}
	}
	for i, u := range policies {
		if u.Status.State == ai.UsageBlocked || u.Status.State == ai.UsageSuspended {
			return nil, price, "", apierr.New(402, apierr.CodeBudgetExceeded, "organization blocks usage")
		}
		b := u.Spec.ExternalProviderBudgets.Azure
		if provider == "bedrock" {
			b = u.Spec.ExternalProviderBudgets.Bedrock
		}
		if b == nil {
			continue
		}
		cap, err := limits.Money(string(b.Amount))
		if err != nil {
			return nil, price, "", err
		}
		if cap <= 0 {
			return nil, price, "", apierr.New(402, apierr.CodeBudgetExceeded, "provider budget exhausted")
		}
		history, ok := p.History.(externalHistory)
		if !ok {
			return nil, price, "", apierr.New(503, apierr.CodeUnavailable, "external budget history unavailable")
		}
		start := periodAt(string(b.Period), price.at)
		spent, err := history.ExternalSpend(ctx, scopes[i], provider, u.Spec.Currency, start)
		if err != nil {
			return nil, price, "", err
		}
		n, err := limits.Money(spent)
		if err != nil {
			return nil, price, "", err
		}
		ls = append(ls, limits.Limit{Entity: "external:" + u.Namespace + ":" + provider, Period: start.Format(time.RFC3339), Budget: cap, Spent: n, RequireShared: true})
	}
	if org == "" {
		org = k.Tenant
	}
	return ls, price, org, nil
}
