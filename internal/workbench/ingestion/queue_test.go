package ingestion

import (
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestInvalidQueueIdentity(t *testing.T) {
	q := Queue{Tenant: "tenant-bank", Pool: &pgxpool.Pool{}}
	k := Key{"kb-uid", "source", "document"}
	for _, bad := range []string{"", strings.Repeat("x", 513), "nul\x00revision", string([]byte{0xff})} {
		if err := q.Enqueue(t.Context(), k, bad); err == nil {
			t.Fatal("invalid revision accepted")
		}
	}
	q.Pool = nil
	if _, err := q.Claim(t.Context()); err == nil {
		t.Fatal("missing pool accepted")
	}
	if err := q.Finish(t.Context(), Job{}, true); !errors.Is(err, ErrLeaseLost) {
		t.Fatal(err)
	}
}

func TestPostgresDurableQueue(t *testing.T) {
	dsn := os.Getenv("COZYAI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("organization Postgres fixture required; exercised in CI store job")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "wb_ingest_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") }()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	q := Queue{Pool: pool, Tenant: "tenant-bank"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(q.Migrate(ctx))
	must(q.Migrate(ctx))
	key := Key{"knowledge-uid", "policies", "doc-id"}
	must(q.Enqueue(ctx, key, "v1"))
	must(q.Enqueue(ctx, key, "v1"))
	var claimed atomic.Int32
	var first Job
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			j, e := q.Claim(ctx)
			if e == nil {
				claimed.Add(1)
				mu.Lock()
				first = j
				mu.Unlock()
			} else if !errors.Is(e, pgx.ErrNoRows) {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	if claimed.Load() != 1 || first.Generation != 1 || first.Attempts != 1 {
		t.Fatalf("duplicate claim: %d %#v", claimed.Load(), first)
	}
	must(q.Check(ctx, first))
	active, err := q.AttemptActive(ctx, first.KnowledgeUID, first.Attempt)
	must(err)
	if !active {
		t.Fatal("live attempt not protected from cleanup")
	}
	other := Queue{Pool: pool, Tenant: "tenant-other"}
	if err = other.Check(ctx, first); !errors.Is(err, ErrLeaseLost) {
		t.Fatal("cross-tenant check", err)
	}
	if err = other.Finish(ctx, first, true); !errors.Is(err, ErrLeaseLost) {
		t.Fatal("cross-tenant acknowledgement", err)
	}
	if _, err = other.Claim(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("cross-tenant claim", err)
	}
	must(q.Enqueue(ctx, key, "v2"))
	active, err = q.AttemptActive(ctx, first.KnowledgeUID, first.Attempt)
	must(err)
	if !active {
		t.Fatal("superseded live lease not protected from cleanup")
	}
	if err = q.Check(ctx, first); !errors.Is(err, ErrLeaseLost) {
		t.Fatal("superseded generation valid", err)
	}
	if err = q.Finish(ctx, first, true); !errors.Is(err, ErrLeaseLost) {
		t.Fatal("stale acknowledgement accepted", err)
	}
	if _, err = q.Claim(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("parallel worker before old deadline", err)
	}
	_, err = pool.Exec(ctx, `UPDATE workbench_ingestion SET lease_until=clock_timestamp()-interval '1 second'`)
	must(err)
	active, err = q.AttemptActive(ctx, first.KnowledgeUID, first.Attempt)
	must(err)
	if active {
		t.Fatal("expired lease prevents cleanup")
	}
	// A new Queue instance models process restart; it has no in-memory job state.
	restarted := Queue{Pool: pool, Tenant: q.Tenant}
	second, err := restarted.Claim(ctx)
	must(err)
	if second.Attempt == first.Attempt || second.Generation != 2 || second.Revision != "v2" {
		t.Fatal("lease/version did not advance", second)
	}
	must(restarted.Finish(ctx, second, false))
	if _, err = q.Claim(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("retry backoff bypassed", err)
	}
	for n := 2; n <= MaxAttempts; n++ {
		_, err = pool.Exec(ctx, `UPDATE workbench_ingestion SET available_at=clock_timestamp()-interval '1 second'`)
		must(err)
		j, e := q.Claim(ctx)
		must(e)
		if j.Attempts != n {
			t.Fatalf("attempt %d != %d", j.Attempts, n)
		}
		must(q.Finish(ctx, j, false))
	}
	if _, err = q.Claim(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("exhausted work reclaimed", err)
	}
	var state string
	must(pool.QueryRow(ctx, `SELECT state FROM workbench_ingestion`).Scan(&state))
	if state != "failed" {
		t.Fatal("exhausted row not retained", state)
	}
	must(q.Enqueue(ctx, key, "v2"))
	final, err := q.Claim(ctx)
	must(err)
	must(q.Finish(ctx, final, true))
	must(pool.QueryRow(ctx, `SELECT state FROM workbench_ingestion`).Scan(&state))
	if state != "complete" {
		t.Fatal(state)
	}
	must(q.Enqueue(ctx, key, "v2"))
	next, err := q.Claim(ctx)
	must(err)
	if next.Generation <= final.Generation {
		t.Fatal("periodic ACL refresh reused old generation")
	}
	// A crash on the final attempt is also retained as failed, not stuck pending.
	_, err = pool.Exec(ctx, `UPDATE workbench_ingestion SET attempts=8,lease_until=clock_timestamp()-interval '1 second'`)
	must(err)
	if _, err = q.Claim(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	must(pool.QueryRow(ctx, `SELECT state FROM workbench_ingestion`).Scan(&state))
	if state != "failed" {
		t.Fatal("crashed final attempt not failed", state)
	}
	t.Run("discovery", func(t *testing.T) { testDiscoveryPostgres(t, q) })
	t.Run("synchronization", func(t *testing.T) { testSynchronizedPostgres(t, q) })
}
