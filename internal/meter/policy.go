// Package meter is the metering service of the management cluster: it
// ingests intervals from meter agents, prices usage with RateCards, keeps
// prepaid balances, evaluates UsagePolicies, exports usage and reconciles
// intervals against an independent lifecycle source (DESIGN §9).
package meter

import (
	"fmt"
	"math/big"
	"time"

	"github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/rating"
)

// AnnotationRateCardSeries on a UsagePolicy selects the RateCard series of
// the tenant; without it the tenant is priced with rating.DefaultSeries.
const AnnotationRateCardSeries = "ai.aenix.io/rate-card-series"

// ThresholdBalanceExhausted is the implicit threshold of prepaid policies:
// workloads stop when the available balance reaches zero (DESIGN §5.3).
const ThresholdBalanceExhausted = "balance-exhausted"

// SeriesOf returns the RateCard series of a policy.
func SeriesOf(p *v1alpha1.UsagePolicy) string {
	if p != nil {
		if s := p.Annotations[AnnotationRateCardSeries]; s != "" {
			return s
		}
	}
	return rating.DefaultSeries
}

// severity orders usage states: OK < Warning < Blocked < Suspended.
func severity(s v1alpha1.UsageState) int {
	switch s {
	case v1alpha1.UsageWarning:
		return 1
	case v1alpha1.UsageBlocked:
		return 2
	case v1alpha1.UsageSuspended:
		return 3
	}
	return 0
}

func stateOf(a v1alpha1.UsageAction) v1alpha1.UsageState {
	switch a {
	case v1alpha1.ActionBlockNew:
		return v1alpha1.UsageBlocked
	case v1alpha1.ActionSuspend:
		return v1alpha1.UsageSuspended
	}
	return v1alpha1.UsageWarning
}

// PolicyInput is what a policy is evaluated against.
type PolicyInput struct {
	// Available is balance + credit limit minus usage accrued but not yet
	// charged (prepaid policies only).
	Available *big.Rat
	// Spent is the spend in the current budget period, including accrued
	// usage that is not charged yet.
	Spent *big.Rat
	// Current is the state the tenant is in now.
	Current v1alpha1.UsageState
}

// Decision is the evaluated state of a tenant.
type Decision struct {
	State     v1alpha1.UsageState
	Threshold string
}

type threshold struct {
	name   string
	state  v1alpha1.UsageState
	hit    bool // the threshold condition holds
	inBand bool // the condition holds when relaxed by the hysteresis
}

func amount(a v1alpha1.Amount) *big.Rat {
	if a == "" {
		return new(big.Rat)
	}
	r, err := rating.ParseDecimal(string(a))
	if err != nil {
		return new(big.Rat)
	}
	return r
}

func thresholds(spec v1alpha1.UsagePolicySpec, in PolicyInput) []threshold {
	hyst := amount(spec.Hysteresis)
	var out []threshold
	balance := func(name string, below *big.Rat, inclusive bool, st v1alpha1.UsageState) {
		if in.Available == nil {
			return
		}
		c := in.Available.Cmp(below)
		hit := c < 0 || inclusive && c == 0
		release := new(big.Rat).Add(below, hyst)
		rc := in.Available.Cmp(release)
		out = append(out, threshold{name: name, state: st, hit: hit, inBand: hit || rc < 0 || inclusive && rc == 0 && hyst.Sign() == 0})
	}
	if spec.Prepaid {
		balance(ThresholdBalanceExhausted, new(big.Rat), true, v1alpha1.UsageSuspended)
	}
	for _, t := range spec.Thresholds {
		switch {
		case t.BalanceBelow != nil && spec.Prepaid:
			balance(t.Name, amount(*t.BalanceBelow), false, stateOf(t.Action))
		case t.BudgetPercent != nil && spec.Budget != nil && in.Spent != nil:
			limit := new(big.Rat).Mul(amount(spec.Budget.Amount), big.NewRat(int64(*t.BudgetPercent), 100))
			hit := in.Spent.Cmp(limit) >= 0
			// Spend only grows within a period, so the band is lower by the
			// hysteresis: a lifted budget or a new period releases it.
			band := in.Spent.Cmp(new(big.Rat).Sub(limit, hyst)) >= 0
			out = append(out, threshold{name: t.Name, state: stateOf(t.Action), hit: hit, inBand: band})
		}
	}
	return out
}

// Evaluate decides the state of a tenant with hysteresis: a state is
// entered when a threshold condition holds and left only when the
// available balance is above the threshold by spec.hysteresis (DESIGN
// §9.5). It is a pure function of its input.
func Evaluate(spec v1alpha1.UsagePolicySpec, in PolicyInput) Decision {
	ts := thresholds(spec, in)
	trig := Decision{State: v1alpha1.UsageOK}
	for _, t := range ts {
		if t.hit && severity(t.state) > severity(trig.State) {
			trig = Decision{State: t.state, Threshold: t.name}
		}
	}
	if severity(trig.State) >= severity(in.Current) {
		return trig
	}
	// Below the current state: keep the strongest threshold that is still
	// inside its hysteresis band, capped by the current state.
	keep := trig
	for _, t := range ts {
		st := t.state
		if severity(st) > severity(in.Current) {
			st = in.Current
		}
		if t.inBand && severity(st) > severity(keep.State) {
			keep = Decision{State: st, Threshold: t.name}
		}
	}
	return keep
}

// PeriodStart returns the start of the budget period containing t (UTC).
func PeriodStart(p v1alpha1.BudgetPeriod, t time.Time) time.Time {
	t = t.UTC()
	switch p {
	case "day":
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	case "total":
		return time.Unix(0, 0).UTC()
	}
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// MinStartRequired returns the balance a new workload needs, given its
// hourly price.
func MinStartRequired(spec v1alpha1.UsagePolicySpec, pricePerHour *big.Rat) (*big.Rat, error) {
	m := spec.MinStartBalance
	switch {
	case m == nil:
		return new(big.Rat), nil
	case m.Amount != nil:
		return amount(*m.Amount), nil
	case m.Hours != nil:
		return new(big.Rat).Mul(pricePerHour, big.NewRat(int64(*m.Hours), 1)), nil
	}
	return nil, fmt.Errorf("minStartBalance sets neither amount nor hours")
}
