package store

import (
	"context"
	"errors"
	"time"

	"github.com/tym83/cozyai/internal/usage"
)

// ErrCurrencyMismatch is returned when a ledger entry's currency differs
// from the currency of the tenant's balance.
var ErrCurrencyMismatch = errors.New("currency differs from the balance currency")

// LedgerSourceMeter is the source of ledger entries written by the meter's
// charger. Spend in a period is the negated sum of these entries.
const LedgerSourceMeter = "meter"

// UpsertOutcome says what an interval upsert did.
type UpsertOutcome int

const (
	// IntervalInserted: the first state of the interval was stored.
	IntervalInserted UpsertOutcome = iota
	// IntervalUpdated: a higher sequence replaced the stored state.
	IntervalUpdated
	// IntervalStale: the sequence was not higher than the stored one.
	IntervalStale
	// IntervalClosed: the interval is already closed and is never reopened.
	IntervalClosed
)

// IntervalRecord is a stored interval with its charging progress.
type IntervalRecord struct {
	usage.IntervalUsage
	// ChargedUntil is the end of the charged prefix [Start, ChargedUntil).
	ChargedUntil *time.Time
	// ChargedAmount is the rounded price of the charged prefix.
	ChargedAmount Decimal
	RateCard      string
	UpdatedAt     time.Time
}

// IntervalCharge advances the charged prefix of an interval and writes the
// ledger entries of the difference, in one transaction.
type IntervalCharge struct {
	IntervalID string
	// PrevChargedUntil must equal the stored value (optimistic lock);
	// otherwise ErrConflict and nothing is written.
	PrevChargedUntil *time.Time
	ChargedUntil     time.Time
	ChargedAmount    Decimal
	RateCard         string
	// Entries may be empty when the difference rounds to zero.
	Entries []BalanceUpdate
}

// TenantUsageState is the evaluated UsagePolicy state of a tenant.
type TenantUsageState struct {
	Tenant           string
	State            string
	ActiveThreshold  string
	WorkloadsStopped bool
	Since            time.Time
	UpdatedAt        time.Time
}

// ClosedPeriod is a frozen billing period report.
type ClosedPeriod struct {
	Tenant   string
	Start    time.Time
	End      time.Time
	Report   []byte
	ClosedAt time.Time
}

// LifecycleEvent is an observation of a billable object's lifecycle in a
// workload cluster, recorded for reconciliation.
type LifecycleEvent struct {
	WorkloadCluster string    `json:"workloadCluster"`
	ObjectUID       string    `json:"objectUid"`
	Reason          string    `json:"reason"`
	At              time.Time `json:"at"`
	Namespace       string    `json:"namespace,omitempty"`
	Name            string    `json:"name,omitempty"`
	Product         string    `json:"product,omitempty"`
}

// ReconciliationReport is the outcome of one reconciliation run.
type ReconciliationReport struct {
	ID              int64
	WorkloadCluster string
	WindowStart     time.Time
	WindowEnd       time.Time
	Report          []byte
	CreatedAt       time.Time
}

// MeterStore is everything the meter keeps in Postgres. It is owned by the
// meter; the Postgres implementation is PGMeter, an in-memory one for tests
// lives in internal/meter/memstore, and both pass storetest.RunMeterStore.
type MeterStore interface {
	Balances
	// BillingSnapshot reads balance and unsettled usage from one consistent snapshot.
	BillingSnapshot(context.Context, string) (Balance, []IntervalRecord, error)

	// GetWatermark and AdvanceWatermark are Watermarks.Get and
	// Watermarks.Advance (renamed because Balances also has Get).
	GetWatermark(ctx context.Context, consumer string, stream ExportStream) (Watermark, error)
	AdvanceWatermark(ctx context.Context, consumer string, stream ExportStream, w Watermark) error

	// UpsertInterval stores a state of an interval: insert, or replace when
	// the sequence is higher and the stored interval is open. The start of
	// an interval never changes after insert; an end before the stored
	// start is clamped to it.
	UpsertInterval(ctx context.Context, iv usage.IntervalUsage) (UpsertOutcome, error)
	GetInterval(ctx context.Context, id string) (IntervalRecord, error)
	// ListUnsettled pages billable intervals that are open or whose charged
	// prefix differs from their end, ordered by id.
	ListUnsettled(ctx context.Context, afterID string, limit int) ([]IntervalRecord, error)
	// ListOpenIntervals returns open billable intervals of a tenant, or of
	// all tenants when tenant is empty.
	ListOpenIntervals(ctx context.Context, tenant string) ([]IntervalRecord, error)
	// ListIntervalsOverlapping returns intervals of a tenant (or of a
	// workload cluster when cluster is set) that overlap [from, to); an
	// open interval extends to its checkpoint.
	ListIntervalsOverlapping(ctx context.Context, tenant, cluster string, from, to time.Time) ([]IntervalRecord, error)
	// ListIntervalsAfter pages intervals by (updated_at, id) strictly after
	// the watermark and updated before `before`.
	ListIntervalsAfter(ctx context.Context, after Watermark, before time.Time, limit int) ([]IntervalRecord, Watermark, error)
	ApplyIntervalCharge(ctx context.Context, c IntervalCharge) error

	// ListTokenUsageAfter pages usage_events by (inserted_at, request_id)
	// strictly after the watermark and inserted before `before`.
	ListTokenUsageAfter(ctx context.Context, after Watermark, before time.Time, limit int) ([]usage.TokenUsage, Watermark, error)
	// ListTokenUsage returns a tenant's requests finished in [from, to).
	ListTokenUsage(ctx context.Context, tenant string, from, to time.Time) ([]usage.TokenUsage, error)

	// SumCharges is the spend of a tenant in [from, to): the negated sum of
	// ledger entries with source LedgerSourceMeter created in the range.
	SumCharges(ctx context.Context, tenant string, from, to time.Time) (Decimal, error)

	GetTenantState(ctx context.Context, tenant string) (TenantUsageState, error)
	SetTenantState(ctx context.Context, s TenantUsageState) error
	ListTenantStates(ctx context.Context) ([]TenantUsageState, error)

	// ClosePeriod freezes a period report; closing an already closed period
	// is a no-op that keeps the first report.
	ClosePeriod(ctx context.Context, p ClosedPeriod) error
	GetClosedPeriod(ctx context.Context, tenant string, start time.Time) (ClosedPeriod, error)
	// LastClosedEnd returns the end of the latest closed period of a tenant,
	// or the zero time.
	LastClosedEnd(ctx context.Context, tenant string) (time.Time, error)

	// RecordLifecycle inserts observations idempotently.
	RecordLifecycle(ctx context.Context, events []LifecycleEvent) error
	ListLifecycle(ctx context.Context, cluster string, from, to time.Time) ([]LifecycleEvent, error)
	SaveReconciliation(ctx context.Context, r ReconciliationReport) (int64, error)
	ListReconciliations(ctx context.Context, cluster string, limit int) ([]ReconciliationReport, error)
}
