package gateway

import (
	"context"
	"fmt"
	"time"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/limits"
	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

type Policy struct {
	Client                                     client.Reader
	History                                    store.UsageHistory
	TenantRPM, TenantTPM                       int64
	DefaultRPM, DefaultTPM, DefaultConcurrency int64
}
type Price struct {
	book                    *rating.Book
	series, model, provider string
	policyVersion           string
	at                      time.Time
}

func (p Price) Cost(input, output, cached int64) (int64, error) {
	return p.CostParts(input, output, cached, 0)
}
func (p Price) CostParts(input, output, cached, written int64) (int64, error) {
	if p.book == nil {
		return 0, nil
	}
	cost, err := p.book.TokenCost(p.series, usage.TokenUsage{Attribution: usage.Attribution{Model: p.model, Provider: p.provider}, StartedAt: p.at, InputTokens: input, OutputTokens: output, CachedInputTokens: cached, CacheWriteInputTokens: written})
	if err != nil {
		return 0, err
	}
	n := rating.Nano(cost.Amount)
	if !n.IsInt64() || n.Sign() < 0 || n.Int64() > 1<<52 {
		return 0, fmt.Errorf("token cost exceeds exact counter range")
	}
	return n.Int64(), nil
}
func validBudget(b *ai.Budget) bool {
	n, e := limits.Money(string(b.Amount))
	return e == nil && n > 0 && (b.Period == "" || b.Period == "day" || b.Period == "month" || b.Period == "total")
}
func period(s string) time.Time { return periodAt(s, time.Now()) }
func periodAt(s string, n time.Time) time.Time {
	n = n.UTC()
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
	return p.forModel(ctx, k, model, "")
}
func (p *Policy) forModel(ctx context.Context, k store.APIKey, model, provider string) ([]limits.Limit, Price, error) {
	now := time.Now().UTC()
	l := limits.Limit{Entity: "k:" + k.ID, RPM: p.DefaultRPM, TPM: p.DefaultTPM, Concurrency: p.DefaultConcurrency, Period: periodAt(k.BudgetPeriod, now).Format(time.RFC3339)}
	if k.RPMLimit != nil {
		l.RPM = int64(*k.RPMLimit)
	}
	if k.TPMLimit != nil {
		l.TPM = *k.TPMLimit
	}
	if k.MaxConcurrency != nil {
		l.Concurrency = int64(*k.MaxConcurrency)
	}
	price := Price{at: now}
	var u ai.UsagePolicy
	err := p.Client.Get(ctx, types.NamespacedName{Namespace: k.Tenant, Name: "default"}, &u)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, price, err
	}
	series := rating.SeriesOf(&u)

	var cards ai.RateCardList
	if err := p.Client.List(ctx, &cards); err != nil {
		return nil, price, err
	}
	book, err := rating.NewBook(cards.Items)
	if err != nil {
		return nil, price, err
	}
	card, cardErr := book.At(series, now)
	prices := card.Spec.Tokens
	if provider != "" {
		if err != nil || cardErr != nil || u.Spec.Currency == "" || u.Spec.Currency != card.Spec.Currency {
			return nil, price, apierr.New(503, apierr.CodeUnavailable, "external currency or rate policy unavailable")
		}
		switch provider {
		case "azure":
			prices = card.Spec.ExternalTokens.Azure
		case "bedrock":
			prices = card.Spec.ExternalTokens.Bedrock
		default:
			return nil, price, apierr.New(503, apierr.CodeUnavailable, "unknown provider")
		}
		if _, ok := prices[model]; !ok {
			return nil, price, apierr.New(503, apierr.CodeUnavailable, "external model is unpriced")
		}
	}
	if _, ok := prices[model]; ok && cardErr == nil {
		price = Price{book: book, series: series, model: model, provider: provider, policyVersion: u.ResourceVersion, at: now}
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
		events, err := p.History.ListByKey(ctx, k.ID, periodAt(k.BudgetPeriod, now))
		if err != nil {
			return nil, price, err
		}
		for _, event := range events {
			if event.StatusCode >= 400 && !event.Uncertain {
				continue
			}
			cost, err := book.TokenCost(series, event)
			if err != nil {
				return nil, price, err
			}
			if event.Uncertain && event.RatedCost != nil {
				cost.Amount, err = rating.ParseDecimal(event.RatedCost.Amount)
				if err != nil {
					return nil, price, err
				}
			}
			units := rating.Nano(cost.Amount)
			if !units.IsInt64() {
				return nil, price, fmt.Errorf("budget cost overflow")
			}
			n := units.Int64()

			if n > 1<<52-l.Spent {
				return nil, price, apierr.New(503, apierr.CodeUnavailable, "budget history exceeds exact counter range")
			}
			l.Spent += n
		}

	}
	out := []limits.Limit{l, {Entity: "t:" + k.Tenant, RPM: p.TenantRPM, TPM: p.TenantTPM, Period: periodAt("month", now).Format(time.RFC3339)}}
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
		if h, ok := p.History.(interface {
			ExternalHeld(context.Context, string, string, time.Time) (string, error)
		}); ok {
			held, err := h.ExternalHeld(ctx, k.Tenant, u.Spec.Currency, periodAt(string(u.Spec.Budget.Period), now))
			if err != nil {
				return nil, price, err
			}
			units, err := limits.Money(held)
			if err != nil || units < 0 || units > 1<<52-spent {
				return nil, price, apierr.New(503, apierr.CodeUnavailable, "external hold history invalid")
			}
			spent += units
		} else if provider != "" {
			return nil, price, apierr.New(503, apierr.CodeUnavailable, "external hold history unavailable")
		}
		out[1].Budget = n
		out[1].Spent = spent
		out[1].Period = periodAt(string(u.Spec.Budget.Period), now).Format(time.RFC3339)
	}
	if provider != "" {
		for i := range out {
			out[i].RequireShared = true
		}
	}
	return out, price, nil
}
