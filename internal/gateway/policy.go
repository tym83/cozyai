package gateway

import (
	"context"
	"time"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/limits"
	"github.com/tym83/cozyai/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Policy struct {
	Client                                     client.Reader
	Sums                                       store.UsageSums
	DefaultRPM, DefaultTPM, DefaultConcurrency int64
}
type Price struct{ Input, Output, Cached string }

func (p Price) Cost(input, output, cached int64) (int64, error) {
	a, e := limits.Cost(p.Input, max(0, input-cached))
	if e != nil {
		return 0, e
	}
	b, e := limits.Cost(p.Output, output)
	if e != nil {
		return 0, e
	}
	c, e := limits.Cost(p.Cached, cached)
	return a + b + c, e
}
func validBudget(b *ai.Budget) bool {
	n, e := limits.Money(string(b.Amount))
	return e == nil && n > 0 && (b.Period == "" || b.Period == "day" || b.Period == "month" || b.Period == "total")
}
func period(s string) time.Time {
	n := time.Now().UTC()
	switch s {
	case "day":
		return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	case "total":
		return time.Unix(0, 0).UTC()
	default:
		return time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
}
func (p *Policy) For(ctx context.Context, k store.APIKey, model string) ([]limits.Limit, Price, error) {
	l := limits.Limit{Entity: "k:" + k.ID, RPM: p.DefaultRPM, TPM: p.DefaultTPM, Concurrency: p.DefaultConcurrency, Period: period(k.BudgetPeriod).Format(time.RFC3339)}
	if k.RPMLimit != nil {
		l.RPM = int64(*k.RPMLimit)
	}
	if k.TPMLimit != nil {
		l.TPM = *k.TPMLimit
	}
	if k.MaxConcurrency != nil {
		l.Concurrency = int64(*k.MaxConcurrency)
	}
	price := Price{"0", "0", "0"}
	var cards ai.RateCardList
	if err := p.Client.List(ctx, &cards); err != nil {
		return nil, price, err
	}
	var latest *ai.RateCard
	for i := range cards.Items {
		c := &cards.Items[i]
		if (c.Spec.Series == "" || c.Spec.Series == "default") && !c.Spec.EffectiveFrom.After(time.Now()) && (latest == nil || c.Spec.EffectiveFrom.After(latest.Spec.EffectiveFrom.Time)) {
			latest = c
		}
	}
	prices := map[string]ai.TokenPrice{}
	if latest != nil {
		prices = latest.Spec.Tokens
	}
	if v, ok := prices[model]; ok {
		price = Price{string(v.InputPerMillion), string(v.OutputPerMillion), string(v.InputPerMillion)}
		if v.CachedInputPerMillion != nil {
			price.Cached = string(*v.CachedInputPerMillion)
		}
	}
	if k.Budget != nil {
		var err error
		l.Budget, err = limits.Money(string(*k.Budget))
		if err != nil {
			return nil, price, err
		}
		if _, ok := prices[model]; !ok {
			return nil, price, apierr.New(503, apierr.CodeUnavailable, "no token price for budget reservation")
		}
		if p.Sums == nil {
			return nil, price, apierr.New(503, apierr.CodeUnavailable, "budget state unavailable")
		}
		totals, err := p.Sums.SumByKey(ctx, k.ID, period(k.BudgetPeriod))
		if err != nil {
			return nil, price, err
		}
		for _, s := range totals {
			pr, ok := prices[s.Model]
			if !ok {
				return nil, price, apierr.New(503, apierr.CodeUnavailable, "historical token price unavailable")
			}
			v := Price{string(pr.InputPerMillion), string(pr.OutputPerMillion), string(pr.InputPerMillion)}
			if pr.CachedInputPerMillion != nil {
				v.Cached = string(*pr.CachedInputPerMillion)
			}
			n, e := v.Cost(s.InputTokens, s.OutputTokens, s.CachedInputTokens)
			if e != nil {
				return nil, price, e
			}
			l.Spent += n
		}
	}
	out := []limits.Limit{l}
	var u ai.UsagePolicy
	err := p.Client.Get(ctx, types.NamespacedName{Namespace: k.Tenant, Name: "default"}, &u)
	if apierrors.IsNotFound(err) {
		return out, price, nil
	}
	if err != nil {
		return nil, price, err
	}
	if u.Status.State == ai.UsageBlocked || u.Status.State == ai.UsageSuspended {
		return nil, price, apierr.New(402, apierr.CodeInsufficientBalance, "usage policy blocks new requests")
	}
	if u.Spec.Budget != nil {
		n, e := limits.Money(string(u.Spec.Budget.Amount))
		if e != nil {
			return nil, price, e
		}
		spent := int64(0)
		if u.Status.Spent != "" {
			spent, e = limits.Money(u.Status.Spent)
			if e != nil {
				return nil, price, e
			}
		}
		if _, ok := prices[model]; !ok {
			return nil, price, apierr.New(503, apierr.CodeUnavailable, "no token price for budget reservation")
		}
		out = append(out, limits.Limit{Entity: "t:" + k.Tenant, Budget: n, Spent: spent, Period: period(string(u.Spec.Budget.Period)).Format(time.RFC3339)})
	}
	return out, price, nil
}
