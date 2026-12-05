package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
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
	events = slices.Clone(events)
	slices.SortFunc(events, func(a, b usage.TokenUsage) int {
		return strings.Compare(a.Tenant+"/"+a.Provider+"/"+a.StartedAt.UTC().Format("2006-01-02"), b.Tenant+"/"+b.Provider+"/"+b.StartedAt.UTC().Format("2006-01-02"))
	})
	b := &pgx.Batch{}
	for _, e := range events {
		if err := e.Validate(); err != nil {
			return 0, fmt.Errorf("usage event: %w", err)
		}
		b.Queue(`WITH inserted AS (INSERT INTO usage_events (request_id, tenant, org, tier, project, component, user_id, aisystem, key_id, model,
			revision, endpoint, route, input_tokens, output_tokens, cached_input_tokens, estimated, batch, status_code,
			started_at, finished_at, gateway, provider, cache_write_input_tokens, uncertain, rate_card_series, rated_cost)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27)
			ON CONFLICT (request_id) DO NOTHING
 RETURNING tenant,provider,started_at,rated_cost,uncertain), summary AS (
 INSERT INTO external_usage_daily (tenant,provider,currency,day,spent,held)
 SELECT tenant,provider,rated_cost->>'currency',(started_at AT TIME ZONE 'UTC')::date,
 CASE WHEN uncertain THEN 0 ELSE (rated_cost->>'amount')::numeric END,
 CASE WHEN uncertain THEN (rated_cost->>'amount')::numeric ELSE 0 END
 FROM inserted WHERE provider <> ''
 ON CONFLICT (tenant,provider,currency,day) DO UPDATE SET
 spent=external_usage_daily.spent+EXCLUDED.spent,held=external_usage_daily.held+EXCLUDED.held
 RETURNING 1)
 SELECT count(*) FROM inserted`,
			e.RequestID, e.Tenant, e.Org, e.Tier, e.Project, e.Component, e.User, e.AISystem, e.KeyID, e.Model, e.Revision,
			e.Endpoint, e.Route, e.InputTokens, e.OutputTokens, e.CachedInputTokens, e.Estimated, e.Batch, e.StatusCode,
			e.StartedAt.UTC(), e.FinishedAt.UTC(), e.Gateway, e.Provider, e.CacheWriteInputTokens, e.Uncertain, e.RateCardSeries, e.RatedCost)
	}
	inserted := 0
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		res := tx.SendBatch(ctx, b)
		defer res.Close()
		for range events {
			var n int
			err := res.QueryRow().Scan(&n)
			if err != nil {
				return err
			}
			inserted += n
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
	rows, err := s.pool.Query(ctx, `SELECT `+tokenColumns+` FROM usage_events WHERE (inserted_at, request_id) > ($1,$2) ORDER BY inserted_at,request_id LIMIT $3`, after.At, after.ID, limit)
	if err != nil {
		return nil, after, err
	}
	out, ats, err := collectTokens(rows)
	if err != nil || len(out) == 0 {
		return out, after, err
	}
	return out, Watermark{At: ats[len(ats)-1], ID: out[len(out)-1].RequestID}, nil
}

// TokenTotals sums tokens of one model, split by batch.
type TokenTotals struct {
	Model             string `json:"model"`
	Batch             bool   `json:"batch"`
	InputTokens       int64  `json:"inputTokens"`
	OutputTokens      int64  `json:"outputTokens"`
	CachedInputTokens int64  `json:"cachedInputTokens"`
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
	rows, err := s.pool.Query(ctx, `SELECT `+tokenColumns+` FROM usage_events WHERE key_id=$1 AND finished_at >= $2 ORDER BY finished_at,request_id`, key, since)
	if err != nil {
		return nil, err
	}
	out, _, err := collectTokens(rows)
	return out, err
}

// ExternalSpend returns durable charges plus uncertain holds for exact tenant scopes.
func (s *PGUsageEvents) ExternalSpend(ctx context.Context, tenants []string, provider, currency string, since time.Time) (string, error) {
	var total string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(spent+held),0)::text FROM external_usage_daily WHERE tenant=ANY($1) AND provider=$2 AND currency=$3 AND day >= ($4::timestamptz AT TIME ZONE 'UTC')::date`, tenants, provider, currency, since).Scan(&total)
	return total, err
}

// ExternalHeld supplies non-invoiced reservations when rebuilding shared tenant budgets.
func (s *PGUsageEvents) ExternalHeld(ctx context.Context, tenant, currency string, since time.Time) (string, error) {
	var held string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(held),0)::text FROM external_usage_daily WHERE tenant=$1 AND currency=$2 AND day >= ($3::timestamptz AT TIME ZONE 'UTC')::date`, tenant, currency, since).Scan(&held)
	return held, err
}

// SumByTenant is the organization API's bounded, tenant-filtered usage view.
func (s *PGUsageEvents) SumByTenant(ctx context.Context, tenant string, from, to time.Time) ([]TokenTotals, error) {
	rows, err := s.pool.Query(ctx, `SELECT model,batch,sum(input_tokens)::bigint,sum(output_tokens)::bigint,sum(cached_input_tokens)::bigint FROM usage_events WHERE tenant=$1 AND finished_at >= $2 AND finished_at < $3 GROUP BY model,batch ORDER BY model,batch`, tenant, from, to)
	if err != nil {
		return nil, fmt.Errorf("sum organization usage: %w", err)
	}
	defer rows.Close()
	out := []TokenTotals{}
	for rows.Next() {
		var t TokenTotals
		if err := rows.Scan(&t.Model, &t.Batch, &t.InputTokens, &t.OutputTokens, &t.CachedInputTokens); err != nil {
			return nil, fmt.Errorf("sum organization usage: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read organization usage: %w", err)
	}
	return out, nil
}
