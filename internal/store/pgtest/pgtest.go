// Package pgtest provides a migrated Postgres schema per test for
// integration tests. Tests are skipped unless COZYAI_TEST_PG_DSN is set;
// CI sets it and runs tests whose names contain "Postgres".
package pgtest

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

// Pool returns a pool bound to a fresh, fully migrated schema that is
// dropped after the test.
func Pool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("COZYAI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("COZYAI_TEST_PG_DSN is not set")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("cozyai_test_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(context.Background())
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := store.Migrate(ctx, pool, 0); err != nil {
		t.Fatal(err)
	}
	return pool
}

// InsertTokens writes gateway usage rows the way the gateway does
// (ON CONFLICT (request_id) DO NOTHING).
func InsertTokens(t testing.TB, pool *pgxpool.Pool) func(...usage.TokenUsage) {
	return func(events ...usage.TokenUsage) {
		t.Helper()
		for _, u := range events {
			_, err := pool.Exec(context.Background(), `INSERT INTO usage_events (request_id, tenant, org, tier, project, component, user_id, aisystem,
	key_id, model, revision, endpoint, route, input_tokens, output_tokens, cached_input_tokens, estimated, batch, status_code, started_at, finished_at, gateway)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22) ON CONFLICT (request_id) DO NOTHING`,
				u.RequestID, u.Tenant, u.Org, u.Tier, u.Project, u.Component, u.User, u.AISystem, u.KeyID, u.Model, u.Revision, u.Endpoint, u.Route,
				u.InputTokens, u.OutputTokens, u.CachedInputTokens, u.Estimated, u.Batch, u.StatusCode, u.StartedAt, u.FinishedAt, u.Gateway)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}
