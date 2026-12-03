package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestEmbeddedMigrationsLoad(t *testing.T) {
	ms, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) == 0 || ms[0].Version != 1 || ms[0].Name != "init" {
		t.Fatalf("unexpected migrations: %+v", ms)
	}
}

func TestLoadMigrationsValidation(t *testing.T) {
	cases := []struct {
		name    string
		files   fstest.MapFS
		wantErr string
		wantNoT bool
	}{
		{name: "ok", files: fstest.MapFS{"m/0001_a.sql": {Data: []byte("SELECT 1")}, "m/0002_b.sql": {Data: []byte(NoTransactionDirective + "\nCREATE INDEX CONCURRENTLY x ON y (z)")}}, wantNoT: true},
		{name: "gap", files: fstest.MapFS{"m/0001_a.sql": {}, "m/0003_c.sql": {}}, wantErr: "contiguous"},
		{name: "bad name", files: fstest.MapFS{"m/1_a.sql": {}}, wantErr: "NNNN_name.sql"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ms, err := loadMigrations(c.files, "m")
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("want %q, got %v", c.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if ms[len(ms)-1].NoTransaction != c.wantNoT {
				t.Fatalf("no-transaction directive not detected")
			}
		})
	}
}

// testPool connects to COZYAI_TEST_PG_DSN in a fresh schema that is dropped
// after the test. Without the variable the test is skipped; CI sets it.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("COZYAI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("COZYAI_TEST_PG_DSN is not set")
	}
	ctx := t.Context()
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
	return pool
}

func TestMigratePostgres(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()

	// Concurrent runs serialise: exactly one applies each migration.
	var wg sync.WaitGroup
	results := make([][]int, 3)
	errs := make([]error, 3)
	for i := range results {
		wg.Go(func() { results[i], errs[i] = Migrate(ctx, pool, 0) })
	}
	wg.Wait()
	total := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		total += len(results[i])
	}
	all, _ := Migrations()
	if total != len(all) {
		t.Fatalf("applied %d migrations across runs, want %d", total, len(all))
	}
	if again, err := Migrate(ctx, pool, 0); err != nil || len(again) != 0 {
		t.Fatalf("second run applied %v, err %v", again, err)
	}

	// An edited migration is refused.
	edited := append([]Migration(nil), all...)
	edited[0].Checksum = "edited"
	if _, err := migrate(ctx, pool, edited, 0); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("want ErrChecksumMismatch, got %v", err)
	}
	// A binary older than the database reports it.
	if _, err := migrate(ctx, pool, nil, 0); !errors.Is(err, ErrDatabaseAhead) {
		t.Fatalf("want ErrDatabaseAhead, got %v", err)
	}

	t.Run("schema contracts", func(t *testing.T) { schemaContracts(t, pool) })
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) error {
	t.Helper()
	_, err := pool.Exec(t.Context(), sql, args...)
	return err
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if err := exec(t, pool, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func wantCheckViolation(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || (pgErr.Code != "23514" && pgErr.Code != "23502") {
		t.Fatalf("want a check or not-null violation, got %v", err)
	}
}

// schemaContracts exercises the invariants other components rely on.
func schemaContracts(t *testing.T, pool *pgxpool.Pool) {
	ctx := t.Context()

	// Key changes are announced on the notify channel.
	listener, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Release()
	mustExec(t, pool, "SELECT 1")
	if _, err := listener.Exec(ctx, "LISTEN "+NotifyChannelAPIKeys); err != nil {
		t.Fatal(err)
	}
	// NOTIFY channels are database-wide even when tests use separate schemas.
	// Deliberately queue an unrelated key change to cover concurrent packages.
	mustExec(t, pool, "SELECT pg_notify($1, $2)", NotifyChannelAPIKeys, "unrelated-key")
	var id string
	if err := pool.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&id); err != nil {
		t.Fatal(err)
	}
	mustExec(t, pool, `INSERT INTO api_keys (id, prefix, hmac, hmac_key_id, owner_kind, owner, tenant, allowed_cidrs) VALUES ($1, 'cz-aaaa', '\x01', 'v1', 'user', 'alice', 'tenant-a', '{10.0.0.0/8}')`, id)
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// NOTIFY channels are database-wide, while parallel packages isolate tables
	// with schemas. Ignore their notifications and still require our own event.
	for {
		n, err := listener.Conn().WaitForNotification(waitCtx)
		if err != nil {
			t.Fatalf("waiting for API key %s notification: %v", id, err)
		}
		if n.Channel == NotifyChannelAPIKeys && n.Payload == id {

			break
		}
	}
	wantCheckViolation(t, exec(t, pool, `INSERT INTO api_keys (id, prefix, hmac, hmac_key_id, owner_kind, owner, tenant, budget) VALUES (gen_random_uuid(), 'cz-b', '\x02', 'v1', 'user', 'a', 't', 5)`))

	// Token usage is idempotent by request id.
	insertUsage := `INSERT INTO usage_events (request_id, tenant, model, endpoint, route, input_tokens, output_tokens, cached_input_tokens, status_code, started_at, finished_at)
		VALUES ('r1', 'tenant-a', 'm', 'ns/ep', 'chat.completions', 10, 5, 2, 200, now(), now()) ON CONFLICT (request_id) DO NOTHING`
	mustExec(t, pool, insertUsage)
	mustExec(t, pool, insertUsage)
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM usage_events`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("usage_events count %d, err %v", count, err)
	}
	wantCheckViolation(t, exec(t, pool, `INSERT INTO usage_events (request_id, tenant, model, endpoint, route, input_tokens, output_tokens, cached_input_tokens, status_code, started_at, finished_at)
		VALUES ('r2', 't', 'm', 'e', 'r', 1, 1, 5, 200, now(), now())`))

	// Intervals: end and end_source go together; GPU needs a class.
	mustExec(t, pool, `INSERT INTO usage_intervals (id, product, tenant, workload_cluster, gpu_class, gpu_count, capacity_class, start_at, checkpoint_at) VALUES ('uid/0', 'gpu-pod', 't', 'cp', 'h100', 1, 'on-demand', now(), now())`)
	wantCheckViolation(t, exec(t, pool, `UPDATE usage_intervals SET end_at = now() WHERE id = 'uid/0'`))
	wantCheckViolation(t, exec(t, pool, `INSERT INTO usage_intervals (id, product, tenant, workload_cluster, gpu_count, capacity_class, start_at, checkpoint_at) VALUES ('u2/0', 'gpu-pod', 't', 'cp', 1, 'on-demand', now(), now())`))

	// Jobs: per-endpoint partition, lease invariant, inline or ref input.
	var part string
	if err := pool.QueryRow(ctx, `SELECT cozyai_ensure_job_partition('ep-1')`).Scan(&part); err != nil {
		t.Fatal(err)
	}
	if again := ""; pool.QueryRow(ctx, `SELECT cozyai_ensure_job_partition('ep-1')`).Scan(&again) != nil || again != part {
		t.Fatalf("partition creation is not idempotent: %q vs %q", again, part)
	}
	mustExec(t, pool, `INSERT INTO serverless_jobs (endpoint_id, id, tenant, input, max_attempts, execution_timeout, ttl) VALUES ('ep-1', gen_random_uuid(), 't', '{"x":1}', 3, '10 minutes', '30 minutes')`)
	var inPart int
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s`, pgx.Identifier{part}.Sanitize())).Scan(&inPart); err != nil || inPart != 1 {
		t.Fatalf("job not routed to its partition: %d, %v", inPart, err)
	}
	wantCheckViolation(t, exec(t, pool, `UPDATE serverless_jobs SET state = 'IN_PROGRESS' WHERE endpoint_id = 'ep-1'`))
	wantCheckViolation(t, exec(t, pool, `INSERT INTO serverless_jobs (endpoint_id, id, tenant, input, input_ref, max_attempts, execution_timeout, ttl) VALUES ('ep-1', gen_random_uuid(), 't', '{}', 's3://b/k', 3, '1 minute', '1 minute')`))

	// Ledger: charges are negative, top-ups positive, keys idempotent.
	mustExec(t, pool, `INSERT INTO balances (tenant, currency) VALUES ('t', 'USD')`)
	mustExec(t, pool, `INSERT INTO balance_updates (idempotency_key, tenant, kind, amount, currency, source) VALUES ('whmcs/1', 't', 'topup', 100, 'USD', 'whmcs')`)
	wantCheckViolation(t, exec(t, pool, `INSERT INTO balance_updates (idempotency_key, tenant, kind, amount, currency, source) VALUES ('charge/x', 't', 'charge', 1, 'USD', 'meter')`))
	var pgErr *pgconn.PgError
	if err := exec(t, pool, `INSERT INTO balance_updates (idempotency_key, tenant, kind, amount, currency, source) VALUES ('whmcs/1', 't', 'topup', 100, 'USD', 'whmcs')`); !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("duplicate idempotency key accepted: %v", err)
	}
	mustExec(t, pool, `INSERT INTO export_watermarks (consumer, stream, watermark) VALUES ('whmcs', 'intervals', now())`)
}
