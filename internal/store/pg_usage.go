package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tym83/cozyai/internal/usage"
)

// PGUsageEvents implements UsageEvents and UsageSums on the platform
// Postgres.
type PGUsageEvents struct {
	pool *pgxpool.Pool
}

// NewPGUsageEvents returns the Postgres usage event repository.
func NewPGUsageEvents(pool *pgxpool.Pool) *PGUsageEvents { return &PGUsageEvents{pool: pool} }

var (
	_ UsageEvents = (*PGUsageEvents)(nil)
	_ UsageSums   = (*PGUsageEvents)(nil)
)

// InsertBatch inserts events in one statement batch; already known request
// ids are skipped.
func (s *PGUsageEvents) InsertBatch(ctx context.Context, events []usage.TokenUsage) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	b := &pgx.Batch{}
	for _, e := range events {
		b.Queue(`INSERT INTO usage_events (request_id, tenant, org, tier, project, component, user_id, aisystem, key_id, model,
			revision, endpoint, route, input_tokens, output_tokens, cached_input_tokens, estimated, batch, status_code,
			started_at, finished_at, gateway)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
			ON CONFLICT (request_id) DO NOTHING`,
			e.RequestID, e.Tenant, e.Org, e.Tier, e.Project, e.Component, e.User, e.AISystem, e.KeyID, e.Model, e.Revision,
			e.Endpoint, e.Route, e.InputTokens, e.OutputTokens, e.CachedInputTokens, e.Estimated, e.Batch, e.StatusCode,
			e.StartedAt.UTC(), e.FinishedAt.UTC(), e.Gateway)
	}
	inserted := 0
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		res := tx.SendBatch(ctx, b)
		defer res.Close()
		for range events {
			tag, err := res.Exec()
			if err != nil {
				return err
			}
			inserted += int(tag.RowsAffected())
		}
		return res.Close()
	})
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

// ListAfter pages events strictly after the watermark in (inserted_at,
// request_id) order.
func (s *PGUsageEvents) ListAfter(ctx context.Context, after Watermark, limit int) ([]usage.TokenUsage, Watermark, error) {
	rows, err := s.pool.Query(ctx, `SELECT request_id, tenant, org, tier, project, component, user_id, aisystem, key_id, model,
		revision, endpoint, route, input_tokens, output_tokens, cached_input_tokens, estimated, batch, status_code, started_at,
		finished_at, gateway, inserted_at
		FROM usage_events WHERE (inserted_at, request_id) > ($1, $2) ORDER BY inserted_at, request_id LIMIT $3`,
		after.At, after.ID, limit)
	if err != nil {
		return nil, after, err
	}
	defer rows.Close()
	var out []usage.TokenUsage
	w := after
	for rows.Next() {
		var e usage.TokenUsage
		var at time.Time
		if err := rows.Scan(&e.RequestID, &e.Tenant, &e.Org, &e.Tier, &e.Project, &e.Component, &e.User, &e.AISystem, &e.KeyID,
			&e.Model, &e.Revision, &e.Endpoint, &e.Route, &e.InputTokens, &e.OutputTokens, &e.CachedInputTokens, &e.Estimated,
			&e.Batch, &e.StatusCode, &e.StartedAt, &e.FinishedAt, &e.Gateway, &at); err != nil {
			return nil, after, err
		}
		out = append(out, e)
		w = Watermark{At: at, ID: e.RequestID}
	}
	return out, w, rows.Err()
}

// TokenTotals sums tokens of one model, split by batch.
type TokenTotals struct {
	Model             string
	Batch             bool
	InputTokens       int64
	OutputTokens      int64
	CachedInputTokens int64
}

// UsageSums aggregates usage_events for budget seeding by the gateway.
type UsageSums interface {
	// SumByKey returns token totals of a key per model since t.
	SumByKey(ctx context.Context, keyID string, since time.Time) ([]TokenTotals, error)
}

// SumByKey sums the key's events finished at or after since.
func (s *PGUsageEvents) SumByKey(ctx context.Context, keyID string, since time.Time) ([]TokenTotals, error) {
	rows, err := s.pool.Query(ctx, `SELECT model, batch, sum(input_tokens)::bigint, sum(output_tokens)::bigint,
		sum(cached_input_tokens)::bigint FROM usage_events WHERE key_id = $1 AND finished_at >= $2 GROUP BY model, batch
		ORDER BY model, batch`, keyID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TokenTotals
	for rows.Next() {
		var t TokenTotals
		if err := rows.Scan(&t.Model, &t.Batch, &t.InputTokens, &t.OutputTokens, &t.CachedInputTokens); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UsageHistory supplies the original timestamps and token counts needed to
// seed budgets with the immutable historical RateCard, rather than today's price.
type UsageHistory interface {
	ListByKey(context.Context, string, time.Time) ([]usage.TokenUsage, error)
}

func (s *PGUsageEvents) ListByKey(ctx context.Context, key string, since time.Time) ([]usage.TokenUsage, error) {
	rows, err := s.pool.Query(ctx, `SELECT model,input_tokens,output_tokens,cached_input_tokens,batch,started_at,finished_at,status_code FROM usage_events WHERE key_id=$1 AND finished_at >= $2 ORDER BY finished_at,request_id`, key, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []usage.TokenUsage{}
	for rows.Next() {
		var e usage.TokenUsage
		if err = rows.Scan(&e.Model, &e.InputTokens, &e.OutputTokens, &e.CachedInputTokens, &e.Batch, &e.StartedAt, &e.FinishedAt, &e.StatusCode); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
