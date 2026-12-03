package rating

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/usage"
)

// DefaultSeries is the RateCard series used when a tenant names none.
const DefaultSeries = "default"

// ErrNoPrice means the effective card has no price for the resources.
var ErrNoPrice = errors.New("no price in the rate card")

// ErrNoRateCard means no card of the series is effective at the time.
var ErrNoRateCard = errors.New("no rate card in effect")

// Card is one RateCard version.
type Card struct {
	Name string
	Spec v1alpha1.RateCardSpec
}

// Book holds every RateCard version, grouped by series and sorted by
// effectiveFrom. It is immutable after construction and safe for
// concurrent use.
type Book struct {
	series map[string][]Card
}

// NewBook builds a book from RateCard objects. Two cards of one series with
// the same effectiveFrom are ambiguous and rejected.
func NewBook(cards []v1alpha1.RateCard) (*Book, error) {
	b := &Book{series: map[string][]Card{}}
	for _, c := range cards {
		s := c.Spec.Series
		if s == "" {
			s = DefaultSeries
		}
		b.series[s] = append(b.series[s], Card{Name: c.Name, Spec: c.Spec})
	}
	for s, cs := range b.series {
		slices.SortFunc(cs, func(a, b Card) int { return a.Spec.EffectiveFrom.Time.Compare(b.Spec.EffectiveFrom.Time) })
		for i := 1; i < len(cs); i++ {
			if cs[i].Spec.EffectiveFrom.Equal(&cs[i-1].Spec.EffectiveFrom) {
				return nil, fmt.Errorf("rate cards %s and %s of series %q have the same effectiveFrom", cs[i-1].Name, cs[i].Name, s)
			}
		}
	}
	return b, nil
}

// At returns the card of series in effect at t: the greatest
// effectiveFrom <= t.
func (b *Book) At(series string, t time.Time) (Card, error) {
	if series == "" {
		series = DefaultSeries
	}
	cs := b.series[series]
	i, _ := slices.BinarySearchFunc(cs, t, func(c Card, t time.Time) int {
		if c.Spec.EffectiveFrom.Time.After(t) {
			return 1
		}
		return -1
	})
	if i == 0 {
		return Card{}, fmt.Errorf("%w: series %q at %s", ErrNoRateCard, series, t.UTC().Format(time.RFC3339))
	}
	return cs[i-1], nil
}

// Resources is what an interval holds while it runs.
type Resources struct {
	Product       usage.Product
	GPUClass      string
	GPUCount      int32
	CPUMillis     int64
	MemoryBytes   int64
	StorageBytes  int64
	ResourceClass string
	CapacityClass usage.CapacityClass
}

// ResourcesOf extracts the priced resources of an interval.
func ResourcesOf(iv usage.IntervalUsage) Resources {
	return Resources{Product: iv.Product, GPUClass: iv.GPUClass, GPUCount: iv.GPUCount, CPUMillis: iv.CPUMillis,
		MemoryBytes: iv.MemoryBytes, StorageBytes: iv.StorageBytes, ResourceClass: iv.ResourceClass, CapacityClass: iv.CapacityClass}
}

var (
	gib          = big.NewRat(1<<30, 1)
	secondsInHr  = big.NewRat(3600, 1)
	millisPerSec = big.NewRat(1000, 1)
	million      = big.NewRat(1_000_000, 1)
)

func price(p v1alpha1.Price) (*big.Rat, error) { return ParseDecimal(string(p)) }

// PerSecond returns the price of one second of res under spec.
func PerSecond(spec v1alpha1.RateCardSpec, res Resources) (*big.Rat, error) {
	switch res.Product {
	case usage.ProductSandbox, usage.ProductSandboxWarm:
		if spec.Sandbox == nil {
			return nil, fmt.Errorf("%w: sandbox", ErrNoPrice)
		}
		if res.Product == usage.ProductSandboxWarm || res.CapacityClass == usage.CapacityReserve {
			return price(spec.Sandbox.WarmPerSecond)
		}
		return price(spec.Sandbox.ActivePerSecond)
	case usage.ProductVolume:
		sp, ok := spec.Storage[res.ResourceClass]
		if !ok {
			return nil, fmt.Errorf("%w: storage class %q", ErrNoPrice, res.ResourceClass)
		}
		p, err := price(sp.PerGiBHour)
		if err != nil {
			return nil, err
		}
		r := new(big.Rat).Mul(p, big.NewRat(res.StorageBytes, 1))
		r.Quo(r, gib)
		return r.Quo(r, secondsInHr), nil
	}
	if res.GPUCount > 0 {
		gp, ok := spec.GPU[res.GPUClass]
		if !ok {
			return nil, fmt.Errorf("%w: GPU class %q", ErrNoPrice, res.GPUClass)
		}
		var unit v1alpha1.Price
		switch {
		case res.Product == usage.ProductWarmNode || res.CapacityClass == usage.CapacityReserve:
			if gp.WarmNodePerSecond == nil {
				return nil, fmt.Errorf("%w: warm reserve of GPU class %q", ErrNoPrice, res.GPUClass)
			}
			unit = *gp.WarmNodePerSecond
		case res.CapacityClass == usage.CapacityInterruptible:
			if gp.InterruptiblePerSecond == nil {
				return nil, fmt.Errorf("%w: interruptible GPU class %q", ErrNoPrice, res.GPUClass)
			}
			unit = *gp.InterruptiblePerSecond
		default:
			unit = gp.OnDemandPerSecond
		}
		p, err := price(unit)
		if err != nil {
			return nil, err
		}
		return p.Mul(p, big.NewRat(int64(res.GPUCount), 1)), nil
	}
	if spec.CPU == nil {
		return nil, fmt.Errorf("%w: CPU", ErrNoPrice)
	}
	vcpu, err := price(spec.CPU.VCPUPerSecond)
	if err != nil {
		return nil, err
	}
	mem, err := price(spec.CPU.MemoryGiBSecond)
	if err != nil {
		return nil, err
	}
	r := new(big.Rat).Mul(vcpu, big.NewRat(res.CPUMillis, 1000))
	m := new(big.Rat).Mul(mem, big.NewRat(res.MemoryBytes, 1))
	m.Quo(m, gib)
	return r.Add(r, m), nil
}

// PerHour returns the hourly price of res under the card of series in
// effect at t (admission, projected burn).
func (b *Book) PerHour(series string, res Resources, t time.Time) (*big.Rat, Card, error) {
	c, err := b.At(series, t)
	if err != nil {
		return nil, Card{}, err
	}
	p, err := PerSecond(c.Spec, res)
	if err != nil {
		return nil, c, err
	}
	return p.Mul(p, secondsInHr), c, nil
}

// Cost is the exact price of res held over [from, to), with every second
// priced by the card in effect at that second. Card is the card in effect
// at the end. Time before the first card of the series is returned as
// Unpriced and not charged.
type Cost struct {
	Amount   *big.Rat
	Card     Card
	Currency string
	Unpriced time.Duration
}

// Cost prices res over [from, to) at millisecond resolution.
func (b *Book) Cost(series string, res Resources, from, to time.Time) (Cost, error) {
	out := Cost{Amount: new(big.Rat)}
	if !to.After(from) {
		if c, err := b.At(series, from); err == nil {
			out.Card, out.Currency = c, c.Spec.Currency
		}
		return out, nil
	}
	if series == "" {
		series = DefaultSeries
	}
	cs := b.series[series]
	if len(cs) == 0 {
		return out, fmt.Errorf("%w: series %q", ErrNoRateCard, series)
	}
	if first := cs[0].Spec.EffectiveFrom.Time; from.Before(first) {
		end := to
		if first.Before(end) {
			end = first
		}
		out.Unpriced = end.Sub(from)
		from = end
	}
	for i := range cs {
		if !from.Before(to) {
			break
		}
		segEnd := to
		if i+1 < len(cs) && cs[i+1].Spec.EffectiveFrom.Time.Before(segEnd) {
			segEnd = cs[i+1].Spec.EffectiveFrom.Time
		}
		if !segEnd.After(from) {
			continue
		}
		c := cs[i]
		if out.Currency != "" && out.Currency != c.Spec.Currency {
			return out, fmt.Errorf("rate cards %s and %s of series %q use different currencies", out.Card.Name, c.Name, series)
		}
		p, err := PerSecond(c.Spec, res)
		if err != nil {
			return out, fmt.Errorf("rate card %s: %w", c.Name, err)
		}
		secs := new(big.Rat).Quo(big.NewRat(segEnd.Sub(from).Milliseconds(), 1), millisPerSec)
		out.Amount.Add(out.Amount, p.Mul(p, secs))
		out.Card, out.Currency = c, c.Spec.Currency
		from = segEnd
	}
	return out, nil
}

// TokenCost prices a gateway request with the card in effect when the
// request started.
func (b *Book) TokenCost(series string, u usage.TokenUsage) (Cost, error) {
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CachedInputTokens < 0 || u.CacheWriteInputTokens < 0 || u.CachedInputTokens > u.InputTokens || u.CacheWriteInputTokens > u.InputTokens-u.CachedInputTokens {
		return Cost{}, errors.New("invalid token counts")
	}
	if u.Provider != "" && u.RatedCost != nil {
		if err := u.Validate(); err != nil {
			return Cost{}, err
		}
		amount, err := ParseDecimal(u.RatedCost.Amount)
		if err != nil || amount.Sign() < 0 {
			return Cost{}, errors.New("invalid external rated cost")
		}
		if u.Uncertain {
			amount = new(big.Rat)
		}
		return Cost{Amount: amount, Card: Card{Name: u.RatedCost.RateCard}, Currency: u.RatedCost.Currency}, nil
	}
	if u.RateCardSeries != "" {
		series = u.RateCardSeries
	}
	c, err := b.At(series, u.StartedAt)
	if err != nil {
		return Cost{Amount: new(big.Rat)}, err
	}
	out := Cost{Amount: new(big.Rat), Card: c, Currency: c.Spec.Currency}
	prices := c.Spec.Tokens
	switch u.Provider {
	case "", "internal":
	case "azure":
		prices = c.Spec.ExternalTokens.Azure
	case "bedrock":
		prices = c.Spec.ExternalTokens.Bedrock
	default:
		return out, fmt.Errorf("unknown provider %q", u.Provider)
	}
	tp, ok := prices[u.Model]
	if !ok {
		return out, fmt.Errorf("%w: model %q", ErrNoPrice, u.Model)
	}
	in, err := price(tp.InputPerMillion)
	if err != nil {
		return out, err
	}
	outp, err := price(tp.OutputPerMillion)
	if err != nil {
		return out, err
	}
	cached := in
	if tp.CachedInputPerMillion != nil {
		if cached, err = price(*tp.CachedInputPerMillion); err != nil {
			return out, err
		}
	}
	written := in
	if tp.CacheWriteInputPerMillion != nil {
		if written, err = price(*tp.CacheWriteInputPerMillion); err != nil {
			return out, err
		}
	}
	if in.Sign() < 0 || outp.Sign() < 0 || cached.Sign() < 0 || written.Sign() < 0 {
		return out, errors.New("negative token price")
	}
	a := new(big.Rat).Mul(in, big.NewRat(u.InputTokens-u.CachedInputTokens-u.CacheWriteInputTokens, 1))
	a.Add(a, new(big.Rat).Mul(written, big.NewRat(u.CacheWriteInputTokens, 1)))
	a.Add(a, new(big.Rat).Mul(cached, big.NewRat(u.CachedInputTokens, 1)))
	a.Add(a, new(big.Rat).Mul(outp, big.NewRat(u.OutputTokens, 1)))
	a.Quo(a, million)
	if u.Batch && c.Spec.BatchDiscountPercent > 0 {
		a.Mul(a, big.NewRat(int64(100-c.Spec.BatchDiscountPercent), 100))
	}
	out.Amount = a
	return out, nil
}
