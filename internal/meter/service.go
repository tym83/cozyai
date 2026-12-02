package meter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

// Configuration reads declarative configuration from Kubernetes, never the ledger.
type Configuration interface {
	Policy(context.Context, string) (*api.UsagePolicy, error)
	Rates(context.Context) (*rating.Book, error)
}

type Service struct {
	Store  store.MeterStore
	Config Configuration
}

func (s *Service) cost(ctx context.Context, iv usage.IntervalUsage, end time.Time) (rating.Cost, error) {
	p, err := s.Config.Policy(ctx, iv.Tenant)
	if err != nil {
		return rating.Cost{}, err
	}
	b, err := s.Config.Rates(ctx)
	if err != nil {
		return rating.Cost{}, err
	}
	c, err := b.Cost(SeriesOf(p), rating.ResourcesOf(iv), iv.Start, end)
	if err == nil && c.Unpriced > 0 {
		err = rating.ErrNoRateCard
	}
	return c, err
}

// Settle charges only confirmed time. Repricing the entire prefix before
// subtracting the previous rounded charge prevents checkpoint rounding drift.
func (s *Service) Settle(ctx context.Context) error {
	after := ""
	for {
		rows, err := s.Store.ListUnsettled(ctx, after, 500)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, iv := range rows {
			end := iv.CheckpointAt
			if iv.End != nil {
				end = *iv.End
			}
			c, err := s.cost(ctx, iv.IntervalUsage, end)
			if err != nil {
				return err
			}
			previous, err := rating.ParseDecimal(string(iv.ChargedAmount))
			if err != nil {
				return err
			}
			delta := new(big.Rat).Sub(rating.Round(c.Amount), previous)
			charge := store.IntervalCharge{IntervalID: iv.IntervalID, PrevChargedUntil: iv.ChargedUntil, ChargedUntil: end, ChargedAmount: store.Decimal(rating.Format(c.Amount)), RateCard: c.Card.Name}
			if delta.Sign() != 0 {
				kind := store.BalanceCharge
				closed, err := s.Store.LastClosedEnd(ctx, iv.Tenant)
				if err != nil {
					return err
				}
				if iv.Start.Before(closed) {
					kind = store.BalanceAdjustment
				}
				charge.Entries = []store.BalanceUpdate{{IdempotencyKey: "charge/" + iv.IntervalID + "/" + end.UTC().Format(time.RFC3339Nano), Tenant: iv.Tenant, Kind: kind, Amount: store.Decimal(rating.Format(delta.Neg(delta))), Currency: c.Currency, Source: store.LedgerSourceMeter, Reference: iv.IntervalID}}
			}
			if err = s.Store.ApplyIntervalCharge(ctx, charge); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
			after = iv.IntervalID
		}
	}
	w, err := s.Store.GetWatermark(ctx, "meter-charger", store.StreamTokens)
	if err != nil {
		return err
	}
	for {
		rows, next, err := s.Store.ListTokenUsageAfter(ctx, w, time.Now().Add(-time.Minute), 500)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		b, err := s.Config.Rates(ctx)
		if err != nil {
			return err
		}
		for _, u := range rows {
			if u.StatusCode >= 400 {
				continue
			}
			p, err := s.Config.Policy(ctx, u.Tenant)
			if err != nil {
				return err
			}
			c, err := b.TokenCost(SeriesOf(p), u)
			if err != nil {
				return err
			}
			kind := store.BalanceCharge
			closed, err := s.Store.LastClosedEnd(ctx, u.Tenant)
			if err != nil {
				return err
			}
			if u.StartedAt.Before(closed) {
				kind = store.BalanceAdjustment
			}
			_, err = s.Store.Apply(ctx, store.BalanceUpdate{IdempotencyKey: "charge/tokens/" + u.RequestID, Tenant: u.Tenant, Kind: kind, Amount: store.Decimal(rating.Format(new(big.Rat).Neg(c.Amount))), Currency: c.Currency, Source: store.LedgerSourceMeter, Reference: u.RequestID})
			if err != nil {
				return err
			}
		}
		if err = s.Store.AdvanceWatermark(ctx, "meter-charger", store.StreamTokens, next); err != nil {
			return err
		}
		w = next
	}
}

// Available includes observed but unsettled usage and projected open intervals.
func (s *Service) Available(ctx context.Context, tenant string, now time.Time) (*big.Rat, *big.Rat, error) {
	balance, err := s.Store.Get(ctx, tenant)
	if errors.Is(err, store.ErrNotFound) {
		balance = store.Balance{}
	} else if err != nil {
		return nil, nil, err
	}
	a, err := rating.ParseDecimal(string(balance.Balance))
	if err != nil {
		return nil, nil, err
	}
	credit, err := rating.ParseDecimal(string(balance.CreditLimit))
	if err != nil {
		return nil, nil, err
	}
	a.Add(a, credit)
	burn := new(big.Rat)
	rows, err := s.unsettled(ctx, tenant)
	if err != nil {
		return nil, nil, err
	}
	b, err := s.Config.Rates(ctx)
	if err != nil {
		return nil, nil, err
	}
	p, err := s.Config.Policy(ctx, tenant)
	if err != nil {
		return nil, nil, err
	}
	for _, iv := range rows {
		end := now
		if iv.End != nil {
			end = *iv.End
		}
		c, err := s.cost(ctx, iv.IntervalUsage, end)
		if err != nil {
			return nil, nil, err
		}
		paid, err := rating.ParseDecimal(string(iv.ChargedAmount))
		if err != nil {
			return nil, nil, err
		}
		a.Sub(a, new(big.Rat).Sub(c.Amount, paid))
		if iv.End != nil {
			continue
		}
		hourly, _, err := b.PerHour(SeriesOf(p), rating.ResourcesOf(iv.IntervalUsage), now)
		if err != nil {
			return nil, nil, err
		}
		burn.Add(burn, hourly)
	}
	return a, burn, nil
}

type AdmissionRequest struct {
	Tenant        string              `json:"tenant"`
	Product       usage.Product       `json:"product"`
	GPUClass      string              `json:"gpuClass"`
	GPUCount      int32               `json:"gpuCount"`
	CapacityClass usage.CapacityClass `json:"capacityClass"`
	CPUMillis     int64               `json:"cpuMillis"`
	MemoryBytes   int64               `json:"memoryBytes"`
}
type AdmissionResult struct {
	Allowed      bool   `json:"allowed"`
	Reason       string `json:"reason,omitempty"`
	PricePerHour string `json:"pricePerHour"`
	Available    string `json:"available"`
}

func (s *Service) Admit(ctx context.Context, r AdmissionRequest, now time.Time) (AdmissionResult, error) {
	out := AdmissionResult{}
	if r.Tenant == "" || r.GPUCount < 0 || r.CPUMillis < 0 || r.MemoryBytes < 0 {
		return out, fmt.Errorf("invalid admission request")
	}
	state, err := s.Store.GetTenantState(ctx, r.Tenant)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return out, err
	}
	if state.State == string(api.UsageBlocked) || state.State == string(api.UsageSuspended) {
		out.Reason = state.State
		return out, nil
	}
	p, err := s.Config.Policy(ctx, r.Tenant)
	if err != nil {
		return out, err
	}
	b, err := s.Config.Rates(ctx)
	if err != nil {
		return out, err
	}
	hourly, card, err := b.PerHour(SeriesOf(p), rating.Resources{Product: r.Product, GPUClass: r.GPUClass, GPUCount: r.GPUCount, CapacityClass: r.CapacityClass, CPUMillis: r.CPUMillis, MemoryBytes: r.MemoryBytes}, now)
	if err != nil {
		out.Reason = "NoRateCard"
		return out, nil
	}
	if p != nil && p.Spec.Currency != card.Spec.Currency {
		return out, store.ErrCurrencyMismatch
	}
	out.PricePerHour = rating.Format(hourly)
	if p == nil || !p.Spec.Prepaid {
		out.Allowed = true
		return out, nil
	}
	available, _, err := s.Available(ctx, r.Tenant, now)
	if err != nil {
		return out, err
	}
	out.Available = rating.Format(available)
	required, err := MinStartRequired(p.Spec, hourly)
	if err != nil {
		return out, err
	}
	if p.Spec.MinStartBalance == nil {
		required = hourly
	}
	out.Allowed = available.Sign() > 0 && available.Cmp(required) >= 0
	if !out.Allowed {
		out.Reason = "MinStartBalance"
	}
	return out, nil
}

type ReportLine struct {
	ID          string            `json:"id"`
	Product     string            `json:"product"`
	Attribution usage.Attribution `json:"attribution"`
	Pricing     usage.Pricing     `json:"pricing"`
}
type Report struct {
	Tenant   string       `json:"tenant"`
	Start    time.Time    `json:"start"`
	End      time.Time    `json:"end"`
	Currency string       `json:"currency"`
	Total    string       `json:"total"`
	Lines    []ReportLine `json:"lines"`
}

func (s *Service) Report(ctx context.Context, tenant string, from, to time.Time) (Report, error) {
	out := Report{Tenant: tenant, Start: from, End: to, Lines: []ReportLine{}}
	if tenant == "" || !to.After(from) {
		return out, fmt.Errorf("tenant and valid period are required")
	}
	frozen, err := s.Store.GetClosedPeriod(ctx, tenant, from)
	if err == nil {
		if !frozen.End.Equal(to) {
			return out, store.ErrConflict
		}
		err = json.Unmarshal(frozen.Report, &out)
		return out, err
	}
	if !errors.Is(err, store.ErrNotFound) {
		return out, err
	}
	rows, err := s.Store.ListIntervalsOverlapping(ctx, tenant, "", from, to)
	if err != nil {
		return out, err
	}
	sum := new(big.Rat)
	add := func(id, product string, a usage.Attribution, c rating.Cost) error {
		if out.Currency != "" && out.Currency != c.Currency {
			return store.ErrCurrencyMismatch
		}
		out.Currency = c.Currency
		sum.Add(sum, rating.Round(c.Amount))
		out.Lines = append(out.Lines, ReportLine{id, product, a, usage.Pricing{RateCard: c.Card.Name, Currency: c.Currency, Amount: rating.Format(c.Amount)}})
		return nil
	}
	for _, r := range rows {
		if !r.Billable {
			continue
		}
		iv := r.IntervalUsage
		if iv.Start.Before(from) {
			iv.Start = from
		}
		end := iv.CheckpointAt
		if iv.End != nil {
			end = *iv.End
		}
		if end.After(to) {
			end = to
		}
		c, err := s.cost(ctx, iv, end)
		if err != nil {
			return out, err
		}
		if err = add(iv.IntervalID, string(iv.Product), iv.Attribution, c); err != nil {
			return out, err
		}
	}
	tokens, err := s.Store.ListTokenUsage(ctx, tenant, from, to)
	if err != nil {
		return out, err
	}
	b, err := s.Config.Rates(ctx)
	if err != nil {
		return out, err
	}
	p, err := s.Config.Policy(ctx, tenant)
	if err != nil {
		return out, err
	}
	for _, u := range tokens {
		if u.StatusCode >= 400 {
			continue
		}
		c, err := b.TokenCost(SeriesOf(p), u)
		if err != nil {
			return out, err
		}
		if err = add(u.RequestID, "tokens", u.Attribution, c); err != nil {
			return out, err
		}
	}
	out.Total = rating.Format(sum)
	return out, nil
}

func (s *Service) unsettled(ctx context.Context, tenant string) ([]store.IntervalRecord, error) {
	var out []store.IntervalRecord
	after := ""
	for {
		rows, err := s.Store.ListUnsettled(ctx, after, 500)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return out, nil
		}
		for _, r := range rows {
			if r.Tenant == tenant {
				out = append(out, r)
			}
			after = r.IntervalID
		}
	}
}
