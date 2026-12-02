package gateway

import (
	"context"
	"fmt"
	"math/big"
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
	History                                    store.UsageHistory
	TenantRPM, TenantTPM                       int64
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
	if e != nil {
		return 0, e
	}
	if a > 1<<52 || b > 1<<52-a || c > 1<<52-a-b {
		return 0, fmt.Errorf("token cost exceeds exact counter range")
	}
	return a + b + c, nil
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
		if err == nil && l.Budget <= 0 {
			return nil, price, apierr.New(402, apierr.CodeBudgetExceeded, "key budget exhausted")
		}
		if err != nil {
			return nil, price, err
		}
		if _, ok := prices[model]; !ok {
			return nil, price, apierr.New(503, apierr.CodeUnavailable, "no token price for budget reservation")
		}
		if p.History == nil {
			return nil, price, apierr.New(503, apierr.CodeUnavailable, "budget history unavailable")
		}
		events, err := p.History.ListByKey(ctx, k.ID, period(k.BudgetPeriod))
		if err != nil {
			return nil, price, err
		}
		for _, event := range events {
			pr, discount, err := historicalPrice(cards.Items, event.Model, event.StartedAt)
			if err != nil {
				return nil, price, err
			}
			n, err := pr.Cost(event.InputTokens, event.OutputTokens, event.CachedInputTokens)
			if err != nil {
				return nil, price, err
			}
			if event.Batch {
				v := new(big.Int).Mul(big.NewInt(n), big.NewInt(int64(100-discount)))
				v.Add(v, big.NewInt(99))
				v.Quo(v, big.NewInt(100))
				if !v.IsInt64() {
					return nil, price, fmt.Errorf("budget cost overflow")
				}
				n = v.Int64()
			}
			if n > 1<<52-l.Spent {
				return nil, price, apierr.New(503, apierr.CodeUnavailable, "budget history exceeds exact counter range")
			}
			l.Spent += n
		}

	}
	out := []limits.Limit{l, {Entity: "t:" + k.Tenant, RPM: p.TenantRPM, TPM: p.TenantTPM, Period: period("month").Format(time.RFC3339)}}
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
		if e == nil && n <= 0 {
			return nil, price, apierr.New(402, apierr.CodeBudgetExceeded, "tenant budget exhausted")
		}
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
		out[1].Budget = n
		out[1].Spent = spent
		out[1].Period = period(string(u.Spec.Budget.Period)).Format(time.RFC3339)
	}
	return out, price, nil
}

func historicalPrice(cards []ai.RateCard, model string, at time.Time) (Price, int32, error) {
	var card *ai.RateCard
	for i := range cards {
		c := &cards[i]
		if (c.Spec.Series == "" || c.Spec.Series == "default") && !c.Spec.EffectiveFrom.After(at) && (card == nil || c.Spec.EffectiveFrom.After(card.Spec.EffectiveFrom.Time)) {
			card = c
		}
	}
	if card != nil {
		if p, ok := card.Spec.Tokens[model]; ok {
			v := Price{string(p.InputPerMillion), string(p.OutputPerMillion), string(p.InputPerMillion)}
			if p.CachedInputPerMillion != nil {
				v.Cached = string(*p.CachedInputPerMillion)
			}
			return v, card.Spec.BatchDiscountPercent, nil
		}
	}
	return Price{}, 0, apierr.New(503, apierr.CodeUnavailable, "historical token price unavailable")
}
