package orgpolicy

import (
	"context"
	"fmt"
	"time"

	"github.com/tym83/cozyai/internal/gateway/guardrails"
)

// Guard skips the global hook only when the organization explicitly disables
// filtering and logging. The service independently resolves the named policy.
type Guard struct {
	Evaluator *Evaluator
	Next      guardrails.Hook
}

// Check applies the organization filter and verifies the echoed generation.
func (g Guard) Check(ctx context.Context, r guardrails.Request) (guardrails.Decision, error) {
	p, err := g.Evaluator.Load(ctx, r.Tenant)
	if err != nil {
		return guardrails.Decision{}, err
	}
	if p != nil && p.Spec.Guardrails == nil {
		return guardrails.Decision{Action: "allow"}, nil
	}
	if g.Next == nil {
		if p == nil {
			return guardrails.Decision{Action: "allow"}, nil
		}
		return guardrails.Decision{}, unavailable()
	}
	d, err := g.Next.Check(ctx, r)
	if err != nil {
		return d, fmt.Errorf("inspect organization request: %w", err)
	}
	if p != nil && (d.PolicyUID != string(p.UID) || d.PolicyGeneration != p.Generation) {
		return guardrails.Decision{}, unavailable()
	}
	return d, nil
}

// StreamBudget returns the filter deadline for this organization.
func (g Guard) StreamBudget(ctx context.Context, tenant, model string) (time.Duration, error) {
	p, err := g.Evaluator.Load(ctx, tenant)
	if err != nil {
		return 0, err
	}
	if p != nil && p.Spec.Guardrails == nil {
		return 5 * time.Second, nil
	}
	if next, ok := g.Next.(interface {
		StreamBudget(context.Context, string, string) (time.Duration, error)
	}); ok {
		budget, err := next.StreamBudget(ctx, tenant, model)
		if err != nil {
			return 0, fmt.Errorf("organization stream budget: %w", err)
		}
		return budget, nil
	}
	return 5 * time.Second, nil
}

// Enabled reports whether filtering is required or policy lookup failed.
func (g Guard) Enabled(ctx context.Context, tenant string) bool {
	p, err := g.Evaluator.Load(ctx, tenant)
	return err != nil || p == nil || p.Spec.Guardrails != nil
}
