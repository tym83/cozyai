// Package storetest holds behavioural suites that every implementation of
// a store interface must pass: the Postgres implementation in CI and the
// in-memory ones used by component tests.
package storetest

import (
	"errors"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

// NewMeterStore returns an empty store and a function that inserts gateway
// token usage into it (usage_events is written by the gateway, not the
// meter, so MeterStore has no insert method).
type NewMeterStore func(t *testing.T) (store.MeterStore, func(...usage.TokenUsage))

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

func ptr[T any](v T) *T { return &v }

func interval(id string, seq int64, start, checkpoint string) usage.IntervalUsage {
	return usage.IntervalUsage{IntervalID: id, Sequence: seq, Product: usage.ProductGPUPod,
		Attribution: usage.Attribution{Tenant: "tenant-a"}, WorkloadCluster: "cp-a", GPUClass: "h100", GPUCount: 1,
		CapacityClass: usage.CapacityOnDemand, Start: ts(start), CheckpointAt: ts(checkpoint), Billable: true}
}

// RunMeterStore runs the MeterStore contract.
func RunMeterStore(t *testing.T, newStore NewMeterStore) {
	t.Run("interval upsert", func(t *testing.T) {
		s, _ := newStore(t)
		ctx := t.Context()
		iv := interval("pod-1/0", 1, "2026-12-01T10:00:00.123Z", "2026-12-01T10:00:00.123Z")
		mustOutcome(t, s, iv, store.IntervalInserted)
		mustOutcome(t, s, iv, store.IntervalStale)
		iv.Sequence, iv.CheckpointAt = 2, ts("2026-12-01T10:01:00Z")
		mustOutcome(t, s, iv, store.IntervalUpdated)
		// A lower sequence arriving late is ignored.
		old := iv
		old.Sequence, old.CheckpointAt = 1, ts("2026-12-01T10:00:30Z")
		mustOutcome(t, s, old, store.IntervalStale)
		// The start never changes; an end before the start is clamped.
		iv.Sequence, iv.Start, iv.End, iv.EndSource = 3, ts("2026-12-01T09:00:00Z"), ptr(ts("2026-12-01T09:30:00Z")), usage.EndPodDeleted
		mustOutcome(t, s, iv, store.IntervalUpdated)
		got, err := s.GetInterval(ctx, "pod-1/0")
		if err != nil {
			t.Fatal(err)
		}
		if !got.Start.Equal(ts("2026-12-01T10:00:00.123Z")) || got.End == nil || !got.End.Equal(got.Start) || got.EndSource != usage.EndPodDeleted {
			t.Fatalf("unexpected record %+v", got)
		}
		// Closed intervals are never reopened.
		iv.Sequence, iv.End, iv.EndSource = 4, nil, ""
		mustOutcome(t, s, iv, store.IntervalClosed)
		if _, err := s.GetInterval(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	})

	t.Run("charges and ledger", func(t *testing.T) {
		s, _ := newStore(t)
		ctx := t.Context()
		mustOutcome(t, s, interval("p/0", 1, "2026-12-01T10:00:00Z", "2026-12-01T10:00:00Z"), store.IntervalInserted)
		if _, err := s.Apply(ctx, store.BalanceUpdate{IdempotencyKey: "whmcs/1", Tenant: "tenant-a", Kind: store.BalanceTopUp, Amount: "10", Currency: "USD", Source: "whmcs"}); err != nil {
			t.Fatal(err)
		}
		// Replay with the same content is a no-op; different content conflicts.
		b, err := s.Apply(ctx, store.BalanceUpdate{IdempotencyKey: "whmcs/1", Tenant: "tenant-a", Kind: store.BalanceTopUp, Amount: "10.0", Currency: "USD", Source: "whmcs"})
		if err != nil || b.Balance != "10.000000000" {
			t.Fatalf("replay: %+v %v", b, err)
		}
		if _, err := s.Apply(ctx, store.BalanceUpdate{IdempotencyKey: "whmcs/1", Tenant: "tenant-a", Kind: store.BalanceTopUp, Amount: "11", Currency: "USD", Source: "whmcs"}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("want ErrConflict, got %v", err)
		}
		if _, err := s.Apply(ctx, store.BalanceUpdate{IdempotencyKey: "eur", Tenant: "tenant-a", Kind: store.BalanceTopUp, Amount: "1", Currency: "EUR", Source: "whmcs"}); !errors.Is(err, store.ErrCurrencyMismatch) {
			t.Fatalf("want ErrCurrencyMismatch, got %v", err)
		}
		until := ts("2026-12-01T10:01:00Z")
		charge := store.IntervalCharge{IntervalID: "p/0", ChargedUntil: until, ChargedAmount: "0.04", RateCard: "rc-1",
			Entries: []store.BalanceUpdate{{IdempotencyKey: "charge/p/0/2026-12-01T10:01:00Z", Tenant: "tenant-a", Kind: store.BalanceCharge,
				Amount: "-0.04", Currency: "USD", Source: store.LedgerSourceMeter, CreatedAt: ts("2026-12-01T10:01:05Z")}}}
		if err := s.ApplyIntervalCharge(ctx, charge); err != nil {
			t.Fatal(err)
		}
		// The optimistic lock refuses a second charge from the same prefix.
		if err := s.ApplyIntervalCharge(ctx, charge); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("want ErrConflict, got %v", err)
		}
		got, _ := s.GetInterval(ctx, "p/0")
		if got.ChargedUntil == nil || !got.ChargedUntil.Equal(until) || got.ChargedAmount != "0.040000000" || got.RateCard != "rc-1" {
			t.Fatalf("charge not stored: %+v", got)
		}
		b, _ = s.Get(ctx, "tenant-a")
		if b.Balance != "9.960000000" {
			t.Fatalf("balance %s", b.Balance)
		}
		spent, err := s.SumCharges(ctx, "tenant-a", ts("2026-12-01T00:00:00Z"), ts("2026-12-02T00:00:00Z"))
		if err != nil || spent != "0.040000000" {
			t.Fatalf("spent %s %v", spent, err)
		}
		ups, _ := s.ListUpdates(ctx, "tenant-a", ts("2026-12-01T10:01:00Z"), ts("2026-12-01T10:02:00Z"))
		if len(ups) != 1 || ups[0].Amount != "-0.040000000" {
			t.Fatalf("ledger %+v", ups)
		}
		if err := s.SetCreditLimit(ctx, "tenant-a", "USD", "5"); err != nil {
			t.Fatal(err)
		}
		if b, _ = s.Get(ctx, "tenant-a"); b.CreditLimit != "5.000000000" {
			t.Fatalf("credit limit %s", b.CreditLimit)
		}
		un, _ := s.ListUnsettled(ctx, "", 10)
		if len(un) != 1 {
			t.Fatalf("open interval must stay unsettled: %+v", un)
		}
	})

	t.Run("listing and watermarks", func(t *testing.T) {
		s, insertTokens := newStore(t)
		ctx := t.Context()
		a := interval("a/0", 1, "2026-12-01T10:00:00Z", "2026-12-01T10:05:00Z")
		b := interval("b/0", 1, "2026-12-01T11:00:00Z", "2026-12-01T11:00:00Z")
		b.Tenant = "tenant-b"
		c := interval("c/0", 1, "2026-12-01T09:00:00Z", "2026-12-01T09:00:00Z")
		c.End, c.EndSource = ptr(ts("2026-12-01T09:30:00Z")), usage.EndContainerTerminated
		for _, iv := range []usage.IntervalUsage{a, b, c} {
			mustOutcome(t, s, iv, store.IntervalInserted)
		}
		open, _ := s.ListOpenIntervals(ctx, "tenant-a")
		if len(open) != 1 || open[0].IntervalID != "a/0" {
			t.Fatalf("open %+v", open)
		}
		ov, _ := s.ListIntervalsOverlapping(ctx, "tenant-a", "", ts("2026-12-01T09:20:00Z"), ts("2026-12-01T10:01:00Z"))
		if len(ov) != 2 || ov[0].IntervalID != "c/0" || ov[1].IntervalID != "a/0" {
			t.Fatalf("overlapping %+v", ov)
		}
		page, w, err := s.ListIntervalsAfter(ctx, store.Watermark{}, time.Now().Add(time.Hour), 2)
		if err != nil || len(page) != 2 {
			t.Fatalf("page %+v %v", page, err)
		}
		rest, w2, _ := s.ListIntervalsAfter(ctx, w, time.Now().Add(time.Hour), 2)
		if len(rest) != 1 || rest[0].IntervalID == page[0].IntervalID || rest[0].IntervalID == page[1].IntervalID {
			t.Fatalf("second page %+v", rest)
		}
		if err := s.AdvanceWatermark(ctx, "whmcs", store.StreamIntervals, w2); err != nil {
			t.Fatal(err)
		}
		if err := s.AdvanceWatermark(ctx, "whmcs", store.StreamIntervals, w); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.GetWatermark(ctx, "whmcs", store.StreamIntervals); got.ID != w2.ID || !got.At.Equal(w2.At) {
			t.Fatalf("watermark moved backwards: %+v", got)
		}

		insertTokens(usage.TokenUsage{RequestID: "r1", Attribution: usage.Attribution{Tenant: "tenant-a", Model: "m"}, Endpoint: "ns/e", Route: "chat.completions",
			InputTokens: 10, OutputTokens: 5, StatusCode: 200, StartedAt: ts("2026-12-01T10:00:00Z"), FinishedAt: ts("2026-12-01T10:00:01Z")})
		toks, tw, _ := s.ListTokenUsageAfter(ctx, store.Watermark{}, time.Now().Add(time.Hour), 10)
		if len(toks) != 1 || tw.ID != "r1" {
			t.Fatalf("tokens %+v %+v", toks, tw)
		}
		if more, _, _ := s.ListTokenUsageAfter(ctx, tw, time.Now().Add(time.Hour), 10); len(more) != 0 {
			t.Fatalf("watermark not exclusive: %+v", more)
		}
		if got, _ := s.ListTokenUsage(ctx, "tenant-a", ts("2026-12-01T00:00:00Z"), ts("2026-12-02T00:00:00Z")); len(got) != 1 {
			t.Fatalf("tenant tokens %+v", got)
		}
	})

	t.Run("tenant state, periods and reconciliation", func(t *testing.T) {
		s, _ := newStore(t)
		ctx := t.Context()
		if st, err := s.GetTenantState(ctx, "t"); !errors.Is(err, store.ErrNotFound) || st.State != "OK" {
			t.Fatalf("default state %+v %v", st, err)
		}
		if err := s.SetTenantState(ctx, store.TenantUsageState{Tenant: "t", State: "Suspended", ActiveThreshold: "zero", WorkloadsStopped: true, Since: ts("2026-12-01T10:00:00Z")}); err != nil {
			t.Fatal(err)
		}
		st, err := s.GetTenantState(ctx, "t")
		if err != nil || st.State != "Suspended" || !st.WorkloadsStopped || st.ActiveThreshold != "zero" {
			t.Fatalf("state %+v %v", st, err)
		}
		if all, _ := s.ListTenantStates(ctx); len(all) != 1 {
			t.Fatalf("states %+v", all)
		}
		p := store.ClosedPeriod{Tenant: "t", Start: ts("2026-11-01T00:00:00Z"), End: ts("2026-12-01T00:00:00Z"), Report: []byte(`{"total":"1"}`)}
		if err := s.ClosePeriod(ctx, p); err != nil {
			t.Fatal(err)
		}
		p.Report = []byte(`{"total":"2"}`)
		if err := s.ClosePeriod(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetClosedPeriod(ctx, "t", p.Start)
		if err != nil || string(got.Report) != `{"total": "1"}` && string(got.Report) != `{"total":"1"}` {
			t.Fatalf("closed period changed: %s %v", got.Report, err)
		}
		if end, _ := s.LastClosedEnd(ctx, "t"); !end.Equal(p.End) {
			t.Fatalf("last closed end %s", end)
		}
		ev := store.LifecycleEvent{WorkloadCluster: "cp", ObjectUID: "u1", Reason: "Started", At: ts("2026-12-01T10:00:00Z"), Name: "p"}
		if err := s.RecordLifecycle(ctx, []store.LifecycleEvent{ev, ev}); err != nil {
			t.Fatal(err)
		}
		if evs, _ := s.ListLifecycle(ctx, "cp", ts("2026-12-01T00:00:00Z"), ts("2026-12-02T00:00:00Z")); len(evs) != 1 {
			t.Fatalf("lifecycle %+v", evs)
		}
		id, err := s.SaveReconciliation(ctx, store.ReconciliationReport{WorkloadCluster: "cp", WindowStart: ts("2026-11-30T00:00:00Z"), WindowEnd: ts("2026-12-01T00:00:00Z"), Report: []byte(`{}`)})
		if err != nil || id == 0 {
			t.Fatalf("save reconciliation %d %v", id, err)
		}
		if rs, _ := s.ListReconciliations(ctx, "cp", 5); len(rs) != 1 || rs[0].ID != id {
			t.Fatalf("reconciliations %+v", rs)
		}
	})
}

func mustOutcome(t *testing.T, s store.MeterStore, iv usage.IntervalUsage, want store.UpsertOutcome) {
	t.Helper()
	got, err := s.UpsertInterval(t.Context(), iv)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("upsert %s#%d: outcome %d, want %d", iv.IntervalID, iv.Sequence, got, want)
	}
}
