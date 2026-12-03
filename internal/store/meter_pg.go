package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tym83/cozyai/internal/usage"
)

// PGMeter implements MeterStore on the platform Postgres.
type PGMeter struct {
	Pool *pgxpool.Pool
}

var _ MeterStore = (*PGMeter)(nil)

const intervalColumns = `id, sequence, product, tenant, org, tier, project, component, user_id, aisystem,
	workload_cluster, namespace, object_kind, object_name, object_uid, resource_class, gpu_class, gpu_count,
	cpu_millis, memory_bytes, storage_bytes, capacity_class, template_id, template_version, start_at, end_at,
	end_source, checkpoint_at, billable, charged_until, charged_amount::text, rate_card, updated_at`

func scanInterval(row pgx.Row) (IntervalRecord, error) {
	var r IntervalRecord
	var endSource *string
	var amount string
	err := row.Scan(&r.IntervalID, &r.Sequence, &r.Product, &r.Tenant, &r.Org, &r.Tier, &r.Project, &r.Component, &r.User, &r.AISystem,
		&r.WorkloadCluster, &r.Namespace, &r.ObjectKind, &r.ObjectName, &r.ObjectUID, &r.ResourceClass, &r.GPUClass, &r.GPUCount,
		&r.CPUMillis, &r.MemoryBytes, &r.StorageBytes, &r.CapacityClass, &r.TemplateID, &r.TemplateVersion, &r.Start, &r.End,
		&endSource, &r.CheckpointAt, &r.Billable, &r.ChargedUntil, &amount, &r.RateCard, &r.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if endSource != nil {
		r.EndSource = usage.EndSource(*endSource)
	}
	r.ChargedAmount = Decimal(amount)
	r.Start = r.Start.UTC()
	r.CheckpointAt = r.CheckpointAt.UTC()
	r.UpdatedAt = r.UpdatedAt.UTC()
	if r.End != nil {
		e := r.End.UTC()
		r.End = &e
	}
	if r.ChargedUntil != nil {
		c := r.ChargedUntil.UTC()
		r.ChargedUntil = &c
	}
	return r, nil
}

func collectIntervals(rows pgx.Rows) ([]IntervalRecord, error) {
	defer rows.Close()
	var out []IntervalRecord
	for rows.Next() {
		r, err := scanInterval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func nullString(s usage.EndSource) *string {
	if s == "" {
		return nil
	}
	v := string(s)
	return &v
}

// UpsertInterval implements MeterStore.
func (p *PGMeter) UpsertInterval(ctx context.Context, iv usage.IntervalUsage) (UpsertOutcome, error) {
	var inserted bool
	err := p.Pool.QueryRow(ctx, `
INSERT INTO usage_intervals (id, sequence, product, tenant, org, tier, project, component, user_id, aisystem,
	workload_cluster, namespace, object_kind, object_name, object_uid, resource_class, gpu_class, gpu_count,
	cpu_millis, memory_bytes, storage_bytes, capacity_class, template_id, template_version, start_at, end_at,
	end_source, checkpoint_at, billable, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29, now())
ON CONFLICT (id) DO UPDATE SET
	sequence = EXCLUDED.sequence,
	end_at = CASE WHEN EXCLUDED.end_at IS NULL THEN NULL ELSE GREATEST(EXCLUDED.end_at, usage_intervals.start_at) END,
	end_source = EXCLUDED.end_source,
	checkpoint_at = GREATEST(usage_intervals.checkpoint_at, EXCLUDED.checkpoint_at),
	billable = EXCLUDED.billable,
	updated_at = now()
WHERE usage_intervals.end_at IS NULL AND EXCLUDED.sequence > usage_intervals.sequence
 AND usage_intervals.tenant = EXCLUDED.tenant AND usage_intervals.workload_cluster = EXCLUDED.workload_cluster
RETURNING (xmax = 0)`,
		iv.IntervalID, iv.Sequence, string(iv.Product), iv.Tenant, iv.Org, iv.Tier, iv.Project, iv.Component, iv.User, iv.AISystem,
		iv.WorkloadCluster, iv.Namespace, iv.ObjectKind, iv.ObjectName, iv.ObjectUID, iv.ResourceClass, iv.GPUClass, iv.GPUCount,
		iv.CPUMillis, iv.MemoryBytes, iv.StorageBytes, string(iv.CapacityClass), iv.TemplateID, iv.TemplateVersion, iv.Start, iv.End,
		nullString(iv.EndSource), iv.CheckpointAt, iv.Billable).Scan(&inserted)
	if err == nil {
		if inserted {
			return IntervalInserted, nil
		}
		return IntervalUpdated, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	var closed bool
	var tenant, cluster string
	if err := p.Pool.QueryRow(ctx, `SELECT end_at IS NOT NULL, tenant, workload_cluster FROM usage_intervals WHERE id = $1`, iv.IntervalID).Scan(&closed, &tenant, &cluster); err != nil {
		return 0, err
	}
	if tenant != iv.Tenant || cluster != iv.WorkloadCluster {
		return 0, ErrConflict
	}
	if closed {
		return IntervalClosed, nil
	}
	return IntervalStale, nil
}

// GetInterval implements MeterStore.
func (p *PGMeter) GetInterval(ctx context.Context, id string) (IntervalRecord, error) {
	return scanInterval(p.Pool.QueryRow(ctx, `SELECT `+intervalColumns+` FROM usage_intervals WHERE id = $1`, id))
}

// ListUnsettled implements MeterStore.
func (p *PGMeter) ListUnsettled(ctx context.Context, afterID string, limit int) ([]IntervalRecord, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+intervalColumns+` FROM usage_intervals
WHERE billable AND (end_at IS NULL OR charged_until IS DISTINCT FROM end_at) AND id > $1 ORDER BY id LIMIT $2`, afterID, limit)
	if err != nil {
		return nil, err
	}
	return collectIntervals(rows)
}

// ListOpenIntervals implements MeterStore.
func (p *PGMeter) ListOpenIntervals(ctx context.Context, tenant string) ([]IntervalRecord, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+intervalColumns+` FROM usage_intervals
WHERE billable AND end_at IS NULL AND ($1 = '' OR tenant = $1) ORDER BY id`, tenant)
	if err != nil {
		return nil, err
	}
	return collectIntervals(rows)
}

// ListIntervalsOverlapping implements MeterStore.
func (p *PGMeter) ListIntervalsOverlapping(ctx context.Context, tenant, cluster string, from, to time.Time) ([]IntervalRecord, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+intervalColumns+` FROM usage_intervals
WHERE ($1 = '' OR tenant = $1) AND ($2 = '' OR workload_cluster = $2)
  AND start_at < $4 AND COALESCE(end_at, checkpoint_at) > $3 ORDER BY start_at, id`, tenant, cluster, from, to)
	if err != nil {
		return nil, err
	}
	return collectIntervals(rows)
}

// ListIntervalsAfter implements MeterStore.
func (p *PGMeter) ListIntervalsAfter(ctx context.Context, after Watermark, before time.Time, limit int) ([]IntervalRecord, Watermark, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+intervalColumns+` FROM usage_intervals
WHERE (updated_at, id) > ($1, $2) AND updated_at < $3 ORDER BY updated_at, id LIMIT $4`, after.At, after.ID, before, limit)
	if err != nil {
		return nil, after, err
	}
	out, err := collectIntervals(rows)
	if err != nil || len(out) == 0 {
		return out, after, err
	}
	last := out[len(out)-1]
	return out, Watermark{At: last.UpdatedAt, ID: last.IntervalID}, nil
}

// ApplyIntervalCharge implements MeterStore.
func (p *PGMeter) ApplyIntervalCharge(ctx context.Context, c IntervalCharge) error {
	return pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE usage_intervals SET charged_until = $2, charged_amount = $3::numeric, rate_card = $4
WHERE id = $1 AND charged_until IS NOT DISTINCT FROM $5`, c.IntervalID, c.ChargedUntil, string(c.ChargedAmount), c.RateCard, c.PrevChargedUntil)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: interval %s was charged concurrently", ErrConflict, c.IntervalID)
		}
		for _, e := range c.Entries {
			if _, err := applyLedger(ctx, tx, e); err != nil {
				return err
			}
		}
		return nil
	})
}

// applyLedger inserts one ledger entry and moves the balance, idempotently.
func applyLedger(ctx context.Context, tx pgx.Tx, u BalanceUpdate) (Balance, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO balances (tenant, currency) VALUES ($1, $2) ON CONFLICT (tenant) DO NOTHING`, u.Tenant, u.Currency); err != nil {
		return Balance{}, err
	}
	var currency string
	if err := tx.QueryRow(ctx, `SELECT currency FROM balances WHERE tenant = $1 FOR UPDATE`, u.Tenant).Scan(&currency); err != nil {
		return Balance{}, err
	}
	if currency != u.Currency {
		return Balance{}, fmt.Errorf("%w: tenant %s has %s, entry %s", ErrCurrencyMismatch, u.Tenant, currency, u.Currency)
	}
	var created *time.Time
	if !u.CreatedAt.IsZero() {
		created = &u.CreatedAt
	}
	tag, err := tx.Exec(ctx, `INSERT INTO balance_updates (idempotency_key, tenant, kind, amount, currency, source, reference, created_at)
VALUES ($1, $2, $3, $4::numeric, $5, $6, $7, COALESCE($8, now())) ON CONFLICT (idempotency_key) DO NOTHING`,
		u.IdempotencyKey, u.Tenant, string(u.Kind), string(u.Amount), u.Currency, u.Source, u.Reference, created)
	if err != nil {
		return Balance{}, err
	}
	if tag.RowsAffected() == 0 {
		var same bool
		if err := tx.QueryRow(ctx, `SELECT tenant = $2 AND kind = $3 AND amount = $4::numeric AND currency = $5 AND source = $6 AND reference = $7
FROM balance_updates WHERE idempotency_key = $1`, u.IdempotencyKey, u.Tenant, string(u.Kind), string(u.Amount), u.Currency, u.Source, u.Reference).Scan(&same); err != nil {
			return Balance{}, err
		}
		if !same {
			return Balance{}, fmt.Errorf("%w: idempotency key %q was used with different content", ErrConflict, u.IdempotencyKey)
		}
	} else if _, err := tx.Exec(ctx, `UPDATE balances SET balance = balance + $2::numeric, updated_at = now() WHERE tenant = $1`, u.Tenant, string(u.Amount)); err != nil {
		return Balance{}, err
	}
	return scanBalance(tx.QueryRow(ctx, `SELECT tenant, currency, balance::text, credit_limit::text, updated_at FROM balances WHERE tenant = $1`, u.Tenant))
}

func scanBalance(row pgx.Row) (Balance, error) {
	var b Balance
	var bal, limit string
	err := row.Scan(&b.Tenant, &b.Currency, &bal, &limit, &b.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	b.Balance, b.CreditLimit, b.UpdatedAt = Decimal(bal), Decimal(limit), b.UpdatedAt.UTC()
	return b, err
}

// Get implements Balances.
func (p *PGMeter) Get(ctx context.Context, tenant string) (Balance, error) {
	return scanBalance(p.Pool.QueryRow(ctx, `SELECT tenant, currency, balance::text, credit_limit::text, updated_at FROM balances WHERE tenant = $1`, tenant))
}

// SetCreditLimit implements Balances.
func (p *PGMeter) SetCreditLimit(ctx context.Context, tenant, currency string, limit Decimal) error {
	return pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO balances (tenant, currency) VALUES ($1, $2) ON CONFLICT (tenant) DO NOTHING`, tenant, currency); err != nil {
			return err
		}
		var cur string
		if err := tx.QueryRow(ctx, `SELECT currency FROM balances WHERE tenant = $1 FOR UPDATE`, tenant).Scan(&cur); err != nil {
			return err
		}
		if cur != currency {
			return fmt.Errorf("%w: tenant %s has %s, policy %s", ErrCurrencyMismatch, tenant, cur, currency)
		}
		_, err := tx.Exec(ctx, `UPDATE balances SET credit_limit = $2::numeric, updated_at = now() WHERE tenant = $1 AND credit_limit <> $2::numeric`, tenant, string(limit))
		return err
	})
}

// Apply implements Balances.
func (p *PGMeter) Apply(ctx context.Context, u BalanceUpdate) (Balance, error) {
	var b Balance
	err := pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		var err error
		b, err = applyLedger(ctx, tx, u)
		return err
	})
	return b, err
}

// ListUpdates implements Balances.
func (p *PGMeter) ListUpdates(ctx context.Context, tenant string, from, to time.Time) ([]BalanceUpdate, error) {
	rows, err := p.Pool.Query(ctx, `SELECT idempotency_key, tenant, kind, amount::text, currency, source, reference, created_at
FROM balance_updates WHERE tenant = $1 AND created_at >= $2 AND created_at < $3 ORDER BY created_at, idempotency_key`, tenant, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BalanceUpdate
	for rows.Next() {
		var u BalanceUpdate
		var kind, amount string
		if err := rows.Scan(&u.IdempotencyKey, &u.Tenant, &kind, &amount, &u.Currency, &u.Source, &u.Reference, &u.CreatedAt); err != nil {
			return nil, err
		}
		u.Kind, u.Amount, u.CreatedAt = BalanceUpdateKind(kind), Decimal(amount), u.CreatedAt.UTC()
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetWatermark implements MeterStore.
func (p *PGMeter) GetWatermark(ctx context.Context, consumer string, stream ExportStream) (Watermark, error) {
	var w Watermark
	err := p.Pool.QueryRow(ctx, `SELECT watermark, last_id FROM export_watermarks WHERE consumer = $1 AND stream = $2`, consumer, string(stream)).Scan(&w.At, &w.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Watermark{}, nil
	}
	w.At = w.At.UTC()
	return w, err
}

// AdvanceWatermark implements MeterStore.
func (p *PGMeter) AdvanceWatermark(ctx context.Context, consumer string, stream ExportStream, w Watermark) error {
	_, err := p.Pool.Exec(ctx, `INSERT INTO export_watermarks (consumer, stream, watermark, last_id) VALUES ($1, $2, $3, $4)
ON CONFLICT (consumer, stream) DO UPDATE SET watermark = EXCLUDED.watermark, last_id = EXCLUDED.last_id, updated_at = now()
WHERE (export_watermarks.watermark, export_watermarks.last_id) < (EXCLUDED.watermark, EXCLUDED.last_id)`, consumer, string(stream), w.At, w.ID)
	return err
}

const tokenColumns = `request_id, tenant, org, tier, project, component, user_id, aisystem, key_id, model, revision, endpoint, route,
	input_tokens, output_tokens, cached_input_tokens, estimated, batch, status_code, started_at, finished_at, gateway, provider, cache_write_input_tokens, uncertain, rate_card_series, rated_cost, inserted_at`

func collectTokens(rows pgx.Rows) ([]usage.TokenUsage, []time.Time, error) {
	defer rows.Close()
	var out []usage.TokenUsage
	var inserted []time.Time
	for rows.Next() {
		var u usage.TokenUsage
		var at time.Time
		if err := rows.Scan(&u.RequestID, &u.Tenant, &u.Org, &u.Tier, &u.Project, &u.Component, &u.User, &u.AISystem, &u.KeyID, &u.Model, &u.Revision,
			&u.Endpoint, &u.Route, &u.InputTokens, &u.OutputTokens, &u.CachedInputTokens, &u.Estimated, &u.Batch, &u.StatusCode,
			&u.StartedAt, &u.FinishedAt, &u.Gateway, &u.Provider, &u.CacheWriteInputTokens, &u.Uncertain, &u.RateCardSeries, &u.RatedCost, &at); err != nil {
			return nil, nil, err
		}
		u.StartedAt, u.FinishedAt = u.StartedAt.UTC(), u.FinishedAt.UTC()
		out = append(out, u)
		inserted = append(inserted, at.UTC())
	}
	return out, inserted, rows.Err()
}

// ListTokenUsageAfter implements MeterStore. It reads usage_events, which
// the gateway writes.
func (p *PGMeter) ListTokenUsageAfter(ctx context.Context, after Watermark, before time.Time, limit int) ([]usage.TokenUsage, Watermark, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+tokenColumns+` FROM usage_events
WHERE (inserted_at, request_id) > ($1, $2) AND inserted_at < $3 ORDER BY inserted_at, request_id LIMIT $4`, after.At, after.ID, before, limit)
	if err != nil {
		return nil, after, err
	}
	out, at, err := collectTokens(rows)
	if err != nil || len(out) == 0 {
		return out, after, err
	}
	return out, Watermark{At: at[len(at)-1], ID: out[len(out)-1].RequestID}, nil
}

// ListTokenUsage implements MeterStore.
func (p *PGMeter) ListTokenUsage(ctx context.Context, tenant string, from, to time.Time) ([]usage.TokenUsage, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+tokenColumns+` FROM usage_events
WHERE tenant = $1 AND finished_at >= $2 AND finished_at < $3 ORDER BY finished_at, request_id`, tenant, from, to)
	if err != nil {
		return nil, err
	}
	out, _, err := collectTokens(rows)
	return out, err
}

// SumCharges implements MeterStore.
func (p *PGMeter) SumCharges(ctx context.Context, tenant string, from, to time.Time) (Decimal, error) {
	var s string
	err := p.Pool.QueryRow(ctx, `SELECT (COALESCE(-SUM(amount), 0))::numeric(24,9)::text FROM balance_updates
WHERE tenant = $1 AND source = $2 AND created_at >= $3 AND created_at < $4`, tenant, LedgerSourceMeter, from, to).Scan(&s)
	return Decimal(s), err
}

// GetTenantState implements MeterStore.
func (p *PGMeter) GetTenantState(ctx context.Context, tenant string) (TenantUsageState, error) {
	var s TenantUsageState
	err := p.Pool.QueryRow(ctx, `SELECT tenant, state, active_threshold, workloads_stopped, since, updated_at FROM tenant_usage_state WHERE tenant = $1`, tenant).
		Scan(&s.Tenant, &s.State, &s.ActiveThreshold, &s.WorkloadsStopped, &s.Since, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return TenantUsageState{Tenant: tenant, State: "OK"}, ErrNotFound
	}
	s.Since, s.UpdatedAt = s.Since.UTC(), s.UpdatedAt.UTC()
	return s, err
}

// SetTenantState implements MeterStore.
func (p *PGMeter) SetTenantState(ctx context.Context, s TenantUsageState) error {
	_, err := p.Pool.Exec(ctx, `INSERT INTO tenant_usage_state (tenant, state, active_threshold, workloads_stopped, since) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (tenant) DO UPDATE SET state = EXCLUDED.state, active_threshold = EXCLUDED.active_threshold,
	workloads_stopped = EXCLUDED.workloads_stopped, since = EXCLUDED.since, updated_at = now()`,
		s.Tenant, s.State, s.ActiveThreshold, s.WorkloadsStopped, s.Since)
	return err
}

// ListTenantStates implements MeterStore.
func (p *PGMeter) ListTenantStates(ctx context.Context) ([]TenantUsageState, error) {
	rows, err := p.Pool.Query(ctx, `SELECT tenant, state, active_threshold, workloads_stopped, since, updated_at FROM tenant_usage_state ORDER BY tenant`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TenantUsageState
	for rows.Next() {
		var s TenantUsageState
		if err := rows.Scan(&s.Tenant, &s.State, &s.ActiveThreshold, &s.WorkloadsStopped, &s.Since, &s.UpdatedAt); err != nil {
			return nil, err
		}
		s.Since, s.UpdatedAt = s.Since.UTC(), s.UpdatedAt.UTC()
		out = append(out, s)
	}
	return out, rows.Err()
}

// ClosePeriod implements MeterStore.
func (p *PGMeter) ClosePeriod(ctx context.Context, c ClosedPeriod) error {
	_, err := p.Pool.Exec(ctx, `INSERT INTO closed_periods (tenant, period_start, period_end, report) VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant, period_start) DO NOTHING`, c.Tenant, c.Start, c.End, c.Report)
	return err
}

// GetClosedPeriod implements MeterStore.
func (p *PGMeter) GetClosedPeriod(ctx context.Context, tenant string, start time.Time) (ClosedPeriod, error) {
	var c ClosedPeriod
	err := p.Pool.QueryRow(ctx, `SELECT tenant, period_start, period_end, report, closed_at FROM closed_periods WHERE tenant = $1 AND period_start = $2`, tenant, start).
		Scan(&c.Tenant, &c.Start, &c.End, &c.Report, &c.ClosedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	c.Start, c.End, c.ClosedAt = c.Start.UTC(), c.End.UTC(), c.ClosedAt.UTC()
	return c, err
}

// LastClosedEnd implements MeterStore.
func (p *PGMeter) LastClosedEnd(ctx context.Context, tenant string) (time.Time, error) {
	var t *time.Time
	if err := p.Pool.QueryRow(ctx, `SELECT max(period_end) FROM closed_periods WHERE tenant = $1`, tenant).Scan(&t); err != nil || t == nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// RecordLifecycle implements MeterStore.
func (p *PGMeter) RecordLifecycle(ctx context.Context, events []LifecycleEvent) error {
	if len(events) == 0 {
		return nil
	}
	b := &pgx.Batch{}
	for _, e := range events {
		b.Queue(`INSERT INTO lifecycle_events (workload_cluster, object_uid, reason, at, namespace, name, product) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT DO NOTHING`, e.WorkloadCluster, e.ObjectUID, e.Reason, e.At, e.Namespace, e.Name, e.Product)
	}
	return p.Pool.SendBatch(ctx, b).Close()
}

// ListLifecycle implements MeterStore.
func (p *PGMeter) ListLifecycle(ctx context.Context, cluster string, from, to time.Time) ([]LifecycleEvent, error) {
	rows, err := p.Pool.Query(ctx, `SELECT workload_cluster, object_uid, reason, at, namespace, name, product FROM lifecycle_events
WHERE workload_cluster = $1 AND at >= $2 AND at < $3 ORDER BY at, object_uid, reason`, cluster, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LifecycleEvent
	for rows.Next() {
		var e LifecycleEvent
		if err := rows.Scan(&e.WorkloadCluster, &e.ObjectUID, &e.Reason, &e.At, &e.Namespace, &e.Name, &e.Product); err != nil {
			return nil, err
		}
		e.At = e.At.UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// SaveReconciliation implements MeterStore.
func (p *PGMeter) SaveReconciliation(ctx context.Context, r ReconciliationReport) (int64, error) {
	var id int64
	err := p.Pool.QueryRow(ctx, `INSERT INTO reconciliation_reports (workload_cluster, window_start, window_end, report) VALUES ($1, $2, $3, $4) RETURNING id`,
		r.WorkloadCluster, r.WindowStart, r.WindowEnd, r.Report).Scan(&id)
	return id, err
}

// ListReconciliations implements MeterStore.
func (p *PGMeter) ListReconciliations(ctx context.Context, cluster string, limit int) ([]ReconciliationReport, error) {
	rows, err := p.Pool.Query(ctx, `SELECT id, workload_cluster, window_start, window_end, report, created_at FROM reconciliation_reports
WHERE $1 = '' OR workload_cluster = $1 ORDER BY window_end DESC, id DESC LIMIT $2`, cluster, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReconciliationReport
	for rows.Next() {
		var r ReconciliationReport
		if err := rows.Scan(&r.ID, &r.WorkloadCluster, &r.WindowStart, &r.WindowEnd, &r.Report, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.WindowStart, r.WindowEnd, r.CreatedAt = r.WindowStart.UTC(), r.WindowEnd.UTC(), r.CreatedAt.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// BillingSnapshot prevents concurrent settlement from double-subtracting or
// omitting charges while admission calculates the available balance.
func (p *PGMeter) BillingSnapshot(ctx context.Context, tenant string) (Balance, []IntervalRecord, error) {
	tx, err := p.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Balance{}, nil, err
	}
	defer tx.Rollback(ctx)
	b, err := scanBalance(tx.QueryRow(ctx, `SELECT tenant,currency,balance::text,credit_limit::text,updated_at FROM balances WHERE tenant=$1`, tenant))
	if errors.Is(err, ErrNotFound) {
		b = Balance{Tenant: tenant}
	} else if err != nil {
		return b, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+intervalColumns+` FROM usage_intervals WHERE tenant=$1 AND billable AND (end_at IS NULL OR charged_until IS DISTINCT FROM end_at) ORDER BY id`, tenant)
	if err != nil {
		return b, nil, err
	}
	intervals, err := collectIntervals(rows)
	if err != nil {
		return b, nil, err
	}
	return b, intervals, tx.Commit(ctx)
}
