// Package memstore is an in-memory store.MeterStore for tests. It follows
// the semantics of store.PGMeter and passes the same storetest suite, so
// that the meter's in-process chaos tests exercise the real contract.
package memstore

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tym83/cozyai/internal/rating"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

// Store is a goroutine-safe in-memory MeterStore.
type Store struct {
	mu         sync.Mutex
	now        func() time.Time
	seq        time.Duration
	intervals  map[string]store.IntervalRecord
	balances   map[string]store.Balance
	ledger     map[string]store.BalanceUpdate
	watermarks map[string]store.Watermark
	tokens     []tokenRow
	states     map[string]store.TenantUsageState
	periods    map[string]store.ClosedPeriod
	lifecycle  map[string]store.LifecycleEvent
	recons     []store.ReconciliationReport
}

type tokenRow struct {
	u        usage.TokenUsage
	inserted time.Time
}

var _ store.MeterStore = (*Store)(nil)

// New returns an empty store whose "now()" is clock (time.Now when nil).
func New(clock func() time.Time) *Store {
	if clock == nil {
		clock = time.Now
	}
	return &Store{now: clock, intervals: map[string]store.IntervalRecord{}, balances: map[string]store.Balance{},
		ledger: map[string]store.BalanceUpdate{}, watermarks: map[string]store.Watermark{}, states: map[string]store.TenantUsageState{},
		periods: map[string]store.ClosedPeriod{}, lifecycle: map[string]store.LifecycleEvent{}}
}

// stamp returns a strictly increasing "now" so that (updated_at, id)
// ordering is total even when the clock does not move between writes.
func (s *Store) stamp() time.Time {
	s.seq += time.Microsecond
	return s.now().UTC().Truncate(time.Microsecond).Add(s.seq)
}

// InsertTokens adds gateway usage events (the gateway's write path).
func (s *Store) InsertTokens(events ...usage.TokenUsage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range events {
		if slices.ContainsFunc(s.tokens, func(r tokenRow) bool { return r.u.RequestID == e.RequestID }) {
			continue
		}
		s.tokens = append(s.tokens, tokenRow{u: e, inserted: s.stamp()})
	}
}

func dec(d store.Decimal) *big.Rat {
	r, err := rating.ParseDecimal(string(d))
	if err != nil {
		panic(err)
	}
	return r
}

// UpsertInterval implements store.MeterStore.
func (s *Store) UpsertInterval(_ context.Context, iv usage.IntervalUsage) (store.UpsertOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	iv = normalize(iv)
	cur, ok := s.intervals[iv.IntervalID]
	if !ok {
		s.intervals[iv.IntervalID] = store.IntervalRecord{IntervalUsage: iv, ChargedAmount: "0.000000000", UpdatedAt: s.stamp()}
		return store.IntervalInserted, nil
	}
	if cur.Tenant != iv.Tenant || cur.WorkloadCluster != iv.WorkloadCluster {
		return 0, store.ErrConflict
	}
	if cur.End != nil {
		return store.IntervalClosed, nil
	}
	if iv.Sequence <= cur.Sequence {
		return store.IntervalStale, nil
	}
	cur.Sequence = iv.Sequence
	if iv.End != nil {
		e := *iv.End
		if e.Before(cur.Start) {
			e = cur.Start
		}
		cur.End = &e
	} else {
		cur.End = nil
	}
	cur.EndSource = iv.EndSource
	if iv.CheckpointAt.After(cur.CheckpointAt) {
		cur.CheckpointAt = iv.CheckpointAt
	}
	cur.Billable = iv.Billable
	cur.UpdatedAt = s.stamp()
	s.intervals[iv.IntervalID] = cur
	return store.IntervalUpdated, nil
}

func normalize(iv usage.IntervalUsage) usage.IntervalUsage {
	iv.Pricing = nil
	iv.Start = iv.Start.UTC().Truncate(time.Microsecond)
	iv.CheckpointAt = iv.CheckpointAt.UTC().Truncate(time.Microsecond)
	if iv.End != nil {
		e := iv.End.UTC().Truncate(time.Microsecond)
		iv.End = &e
	}
	return iv
}

func copyRec(r store.IntervalRecord) store.IntervalRecord {
	if r.End != nil {
		e := *r.End
		r.End = &e
	}
	if r.ChargedUntil != nil {
		c := *r.ChargedUntil
		r.ChargedUntil = &c
	}
	return r
}

// GetInterval implements store.MeterStore.
func (s *Store) GetInterval(_ context.Context, id string) (store.IntervalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.intervals[id]
	if !ok {
		return r, store.ErrNotFound
	}
	return copyRec(r), nil
}

func (s *Store) sorted(filter func(store.IntervalRecord) bool, cmp func(a, b store.IntervalRecord) int) []store.IntervalRecord {
	var out []store.IntervalRecord
	for _, r := range s.intervals {
		if filter(r) {
			out = append(out, copyRec(r))
		}
	}
	if cmp == nil {
		cmp = func(a, b store.IntervalRecord) int { return strings.Compare(a.IntervalID, b.IntervalID) }
	}
	slices.SortFunc(out, cmp)
	return out
}

func unsettled(r store.IntervalRecord) bool {
	if !r.Billable {
		return false
	}
	if r.End == nil {
		return true
	}
	return r.ChargedUntil == nil || !r.ChargedUntil.Equal(*r.End)
}

// ListUnsettled implements store.MeterStore.
func (s *Store) ListUnsettled(_ context.Context, afterID string, limit int) ([]store.IntervalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.sorted(func(r store.IntervalRecord) bool { return unsettled(r) && r.IntervalID > afterID }, nil)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListOpenIntervals implements store.MeterStore.
func (s *Store) ListOpenIntervals(_ context.Context, tenant string) ([]store.IntervalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sorted(func(r store.IntervalRecord) bool {
		return r.Billable && r.End == nil && (tenant == "" || r.Tenant == tenant)
	}, nil), nil
}

// ListIntervalsOverlapping implements store.MeterStore.
func (s *Store) ListIntervalsOverlapping(_ context.Context, tenant, cluster string, from, to time.Time) ([]store.IntervalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sorted(func(r store.IntervalRecord) bool {
		end := r.CheckpointAt
		if r.End != nil {
			end = *r.End
		}
		return (tenant == "" || r.Tenant == tenant) && (cluster == "" || r.WorkloadCluster == cluster) && r.Start.Before(to) && end.After(from)
	}, func(a, b store.IntervalRecord) int {
		if c := a.Start.Compare(b.Start); c != 0 {
			return c
		}
		return strings.Compare(a.IntervalID, b.IntervalID)
	}), nil
}

func after(at time.Time, id string, w store.Watermark) bool {
	if c := at.Compare(w.At); c != 0 {
		return c > 0
	}
	return id > w.ID
}

// ListIntervalsAfter implements store.MeterStore.
func (s *Store) ListIntervalsAfter(_ context.Context, w store.Watermark, before time.Time, limit int) ([]store.IntervalRecord, store.Watermark, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.sorted(func(r store.IntervalRecord) bool {
		return after(r.UpdatedAt, r.IntervalID, w) && r.UpdatedAt.Before(before)
	},
		func(a, b store.IntervalRecord) int {
			if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
				return c
			}
			return strings.Compare(a.IntervalID, b.IntervalID)
		})
	if len(out) > limit {
		out = out[:limit]
	}
	if len(out) == 0 {
		return out, w, nil
	}
	last := out[len(out)-1]
	return out, store.Watermark{At: last.UpdatedAt, ID: last.IntervalID}, nil
}

func eqTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// ApplyIntervalCharge implements store.MeterStore.
func (s *Store) ApplyIntervalCharge(_ context.Context, c store.IntervalCharge) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.intervals[c.IntervalID]
	if !ok || !eqTime(r.ChargedUntil, c.PrevChargedUntil) {
		return fmt.Errorf("%w: interval %s was charged concurrently", store.ErrConflict, c.IntervalID)
	}
	// Validate every entry before writing anything (transaction semantics).
	snapshotB := map[string]store.Balance{}
	for k, v := range s.balances {
		snapshotB[k] = v
	}
	added := []string{}
	for _, e := range c.Entries {
		if _, err := s.applyLocked(e); err != nil {
			s.balances = snapshotB
			for _, k := range added {
				delete(s.ledger, k)
			}
			return err
		}
		added = append(added, e.IdempotencyKey)
	}
	cu := c.ChargedUntil.UTC().Truncate(time.Microsecond)
	r.ChargedUntil = &cu
	r.ChargedAmount = store.Decimal(rating.Format(dec(c.ChargedAmount)))
	r.RateCard = c.RateCard
	s.intervals[c.IntervalID] = r
	return nil
}

func (s *Store) applyLocked(u store.BalanceUpdate) (store.Balance, error) {
	b, ok := s.balances[u.Tenant]
	if !ok {
		b = store.Balance{Tenant: u.Tenant, Currency: u.Currency, Balance: "0.000000000", CreditLimit: "0.000000000", UpdatedAt: s.now().UTC()}
	}
	if b.Currency != u.Currency {
		return store.Balance{}, fmt.Errorf("%w: tenant %s has %s, entry %s", store.ErrCurrencyMismatch, u.Tenant, b.Currency, u.Currency)
	}
	switch {
	case u.Kind == store.BalanceCharge && dec(u.Amount).Sign() > 0, u.Kind == store.BalanceTopUp && dec(u.Amount).Sign() <= 0:
		return store.Balance{}, fmt.Errorf("invalid amount %s for %s", u.Amount, u.Kind)
	}
	if prev, ok := s.ledger[u.IdempotencyKey]; ok {
		if prev.Tenant != u.Tenant || prev.Kind != u.Kind || dec(prev.Amount).Cmp(dec(u.Amount)) != 0 || prev.Currency != u.Currency ||
			prev.Source != u.Source || prev.Reference != u.Reference {
			return store.Balance{}, fmt.Errorf("%w: idempotency key %q was used with different content", store.ErrConflict, u.IdempotencyKey)
		}
		s.balances[u.Tenant] = b
		return b, nil
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = s.now().UTC()
	}
	u.CreatedAt = u.CreatedAt.UTC().Truncate(time.Microsecond)
	u.Amount = store.Decimal(rating.Format(dec(u.Amount)))
	s.ledger[u.IdempotencyKey] = u
	b.Balance = store.Decimal(rating.Format(new(big.Rat).Add(dec(b.Balance), dec(u.Amount))))
	b.UpdatedAt = s.now().UTC()
	s.balances[u.Tenant] = b
	return b, nil
}

// Get implements store.Balances.
func (s *Store) Get(_ context.Context, tenant string) (store.Balance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.balances[tenant]
	if !ok {
		return b, store.ErrNotFound
	}
	return b, nil
}

// SetCreditLimit implements store.Balances.
func (s *Store) SetCreditLimit(_ context.Context, tenant, currency string, limit store.Decimal) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.balances[tenant]
	if !ok {
		b = store.Balance{Tenant: tenant, Currency: currency, Balance: "0.000000000"}
	}
	if b.Currency != currency {
		return fmt.Errorf("%w: tenant %s has %s, policy %s", store.ErrCurrencyMismatch, tenant, b.Currency, currency)
	}
	b.CreditLimit = store.Decimal(rating.Format(dec(limit)))
	b.UpdatedAt = s.now().UTC()
	s.balances[tenant] = b
	return nil
}

// Apply implements store.Balances.
func (s *Store) Apply(_ context.Context, u store.BalanceUpdate) (store.Balance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyLocked(u)
}

// ListUpdates implements store.Balances.
func (s *Store) ListUpdates(_ context.Context, tenant string, from, to time.Time) ([]store.BalanceUpdate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.BalanceUpdate
	for _, u := range s.ledger {
		if u.Tenant == tenant && !u.CreatedAt.Before(from) && u.CreatedAt.Before(to) {
			out = append(out, u)
		}
	}
	slices.SortFunc(out, func(a, b store.BalanceUpdate) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.IdempotencyKey, b.IdempotencyKey)
	})
	return out, nil
}

// GetWatermark implements store.MeterStore.
func (s *Store) GetWatermark(_ context.Context, consumer string, stream store.ExportStream) (store.Watermark, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.watermarks[consumer+"\x00"+string(stream)], nil
}

// AdvanceWatermark implements store.MeterStore.
func (s *Store) AdvanceWatermark(_ context.Context, consumer string, stream store.ExportStream, w store.Watermark) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := consumer + "\x00" + string(stream)
	cur, ok := s.watermarks[k]
	if !ok || after(w.At, w.ID, cur) {
		w.At = w.At.UTC()
		s.watermarks[k] = w
	}
	return nil
}

// ListTokenUsageAfter implements store.MeterStore.
func (s *Store) ListTokenUsageAfter(_ context.Context, w store.Watermark, before time.Time, limit int) ([]usage.TokenUsage, store.Watermark, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []tokenRow
	for _, r := range s.tokens {
		if after(r.inserted, r.u.RequestID, w) && r.inserted.Before(before) {
			rows = append(rows, r)
		}
	}
	slices.SortFunc(rows, func(a, b tokenRow) int {
		if c := a.inserted.Compare(b.inserted); c != 0 {
			return c
		}
		return strings.Compare(a.u.RequestID, b.u.RequestID)
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	out := make([]usage.TokenUsage, len(rows))
	for i, r := range rows {
		out[i] = r.u
	}
	if len(rows) == 0 {
		return out, w, nil
	}
	last := rows[len(rows)-1]
	return out, store.Watermark{At: last.inserted, ID: last.u.RequestID}, nil
}

// ListTokenUsage implements store.MeterStore.
func (s *Store) ListTokenUsage(_ context.Context, tenant string, from, to time.Time) ([]usage.TokenUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []usage.TokenUsage
	for _, r := range s.tokens {
		if r.u.Tenant == tenant && !r.u.FinishedAt.Before(from) && r.u.FinishedAt.Before(to) {
			out = append(out, r.u)
		}
	}
	slices.SortFunc(out, func(a, b usage.TokenUsage) int {
		if c := a.FinishedAt.Compare(b.FinishedAt); c != 0 {
			return c
		}
		return strings.Compare(a.RequestID, b.RequestID)
	})
	return out, nil
}

// SumCharges implements store.MeterStore.
func (s *Store) SumCharges(_ context.Context, tenant string, from, to time.Time) (store.Decimal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := new(big.Rat)
	for _, u := range s.ledger {
		if u.Tenant == tenant && u.Source == store.LedgerSourceMeter && !u.CreatedAt.Before(from) && u.CreatedAt.Before(to) {
			sum.Sub(sum, dec(u.Amount))
		}
	}
	return store.Decimal(rating.Format(sum)), nil
}

// GetTenantState implements store.MeterStore.
func (s *Store) GetTenantState(_ context.Context, tenant string) (store.TenantUsageState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[tenant]
	if !ok {
		return store.TenantUsageState{Tenant: tenant, State: "OK"}, store.ErrNotFound
	}
	return st, nil
}

// SetTenantState implements store.MeterStore.
func (s *Store) SetTenantState(_ context.Context, st store.TenantUsageState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st.Since = st.Since.UTC()
	st.UpdatedAt = s.now().UTC()
	s.states[st.Tenant] = st
	return nil
}

// ListTenantStates implements store.MeterStore.
func (s *Store) ListTenantStates(_ context.Context) ([]store.TenantUsageState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.TenantUsageState
	for _, st := range s.states {
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b store.TenantUsageState) int { return strings.Compare(a.Tenant, b.Tenant) })
	return out, nil
}

func periodKey(tenant string, start time.Time) string {
	return tenant + "\x00" + start.UTC().Format(time.RFC3339Nano)
}

// ClosePeriod implements store.MeterStore.
func (s *Store) ClosePeriod(_ context.Context, p store.ClosedPeriod) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := periodKey(p.Tenant, p.Start)
	if _, ok := s.periods[k]; ok {
		return nil
	}
	p.Start, p.End, p.ClosedAt = p.Start.UTC(), p.End.UTC(), s.now().UTC()
	s.periods[k] = p
	return nil
}

// GetClosedPeriod implements store.MeterStore.
func (s *Store) GetClosedPeriod(_ context.Context, tenant string, start time.Time) (store.ClosedPeriod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.periods[periodKey(tenant, start)]
	if !ok {
		return p, store.ErrNotFound
	}
	return p, nil
}

// LastClosedEnd implements store.MeterStore.
func (s *Store) LastClosedEnd(_ context.Context, tenant string) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last time.Time
	for _, p := range s.periods {
		if p.Tenant == tenant && p.End.After(last) {
			last = p.End
		}
	}
	return last, nil
}

// RecordLifecycle implements store.MeterStore.
func (s *Store) RecordLifecycle(_ context.Context, events []store.LifecycleEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range events {
		e.At = e.At.UTC().Truncate(time.Microsecond)
		k := e.WorkloadCluster + "\x00" + e.ObjectUID + "\x00" + e.Reason + "\x00" + e.At.Format(time.RFC3339Nano)
		if _, ok := s.lifecycle[k]; !ok {
			s.lifecycle[k] = e
		}
	}
	return nil
}

// ListLifecycle implements store.MeterStore.
func (s *Store) ListLifecycle(_ context.Context, cluster string, from, to time.Time) ([]store.LifecycleEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.LifecycleEvent
	for _, e := range s.lifecycle {
		if e.WorkloadCluster == cluster && !e.At.Before(from) && e.At.Before(to) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b store.LifecycleEvent) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		if c := strings.Compare(a.ObjectUID, b.ObjectUID); c != 0 {
			return c
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	return out, nil
}

// SaveReconciliation implements store.MeterStore.
func (s *Store) SaveReconciliation(_ context.Context, r store.ReconciliationReport) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.ID = int64(len(s.recons) + 1)
	r.CreatedAt = s.now().UTC()
	s.recons = append(s.recons, r)
	return r.ID, nil
}

// ListReconciliations implements store.MeterStore.
func (s *Store) ListReconciliations(_ context.Context, cluster string, limit int) ([]store.ReconciliationReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.ReconciliationReport
	for i := len(s.recons) - 1; i >= 0 && len(out) < limit; i-- {
		if cluster == "" || s.recons[i].WorkloadCluster == cluster {
			out = append(out, s.recons[i])
		}
	}
	return out, nil
}

func (s *Store) BillingSnapshot(_ context.Context, tenant string) (store.Balance, []store.IntervalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []store.IntervalRecord
	for _, r := range s.intervals {
		if r.Tenant == tenant && r.Billable && (r.End == nil || r.ChargedUntil == nil || !r.End.Equal(*r.ChargedUntil)) {
			rows = append(rows, copyRec(r))
		}
	}
	return s.balances[tenant], rows, nil
}
