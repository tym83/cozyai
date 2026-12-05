package ingestion

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tym83/cozyai/internal/workbench/connectors"
)

func TestDiscoveryValidation(t *testing.T) {
	q := Queue{Tenant: "bank", Pool: &pgxpool.Pool{}}
	c := DiscoveryCheckpoint{Tenant: "bank", KnowledgeUID: "kb", Source: "source", Revision: "config", Generation: 1, Cursor: "b"}
	for _, tt := range []struct {
		refs    []connectors.Reference
		next    string
		seconds int
	}{
		{nil, "b", 300},
		{nil, "a", 300},
		{nil, "c", 29},
		{nil, "c", 601},
		{[]connectors.Reference{{Key: "a", Revision: "v1"}}, "c", 300},
		{[]connectors.Reference{{Key: "c", Revision: ""}}, "d", 300},
		{[]connectors.Reference{{Key: "d", Revision: "v1"}, {Key: "c", Revision: "v1"}}, "e", 300},
		{[]connectors.Reference{{Key: "d", Revision: "v1"}}, "c", 300},
	} {
		if err := q.CommitDiscovery(t.Context(), c, tt.refs, tt.next, tt.seconds); !errors.Is(err, ErrDiscoveryChanged) {
			t.Fatal(err)
		}
	}
	c.Tenant = "other"
	if err := q.CommitDiscovery(t.Context(), c, nil, "", 300); !errors.Is(err, ErrDiscoveryChanged) {
		t.Fatal(err)
	}
}

// Called by the real Postgres queue test, using its isolated schema.
func testDiscoveryPostgres(t *testing.T, q Queue) {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	c, err := q.BeginDiscovery(ctx, "inventory-kb", "source", "config1")
	must(err)
	duplicate, err := q.BeginDiscovery(ctx, "inventory-kb", "source", "config1")
	must(err)
	refs := []connectors.Reference{{Key: "a", Revision: "v1"}, {Key: "b", Revision: "v2"}}
	must(q.CommitDiscovery(ctx, c, refs, "b", 300))
	if err = q.CommitDiscovery(ctx, duplicate, refs, "b", 300); !errors.Is(err, ErrDiscoveryChanged) {
		t.Fatal("duplicate page accepted", err)
	}
	restarted := Queue{Pool: q.Pool, Tenant: q.Tenant}
	c, err = restarted.BeginDiscovery(ctx, "inventory-kb", "source", "config1")
	must(err)
	if c.Cursor != "b" {
		t.Fatal("cursor lost after restart")
	}
	// Expired remote cursors restart only the fenced scan, preserving queued work.
	must(q.RestartDiscovery(ctx, c))
	if err = q.RestartDiscovery(ctx, c); !errors.Is(err, ErrDiscoveryChanged) {
		t.Fatal("stale cursor reset accepted", err)
	}
	reset, err := q.BeginDiscovery(ctx, "inventory-kb", "source", "config1")
	must(err)
	if reset.Cursor != "" || reset.Generation <= c.Generation {
		t.Fatal("expired scan was not fenced")
	}
	if err = q.CommitDiscovery(ctx, c, nil, "", 300); !errors.Is(err, ErrDiscoveryChanged) {
		t.Fatal("pre-reset page accepted", err)
	}
	changed, err := q.BeginDiscovery(ctx, "inventory-kb", "source", "config2")
	must(err)
	if changed.Cursor != "" || changed.Generation <= c.Generation {
		t.Fatal("configuration did not restart inventory")
	}
	if err = q.CommitDiscovery(ctx, c, []connectors.Reference{{Key: "c", Revision: "v3"}}, "", 300); !errors.Is(err, ErrDiscoveryChanged) {
		t.Fatal("stale config committed", err)
	}
	var count int
	must(q.Pool.QueryRow(ctx, `SELECT count(*) FROM workbench_ingestion WHERE knowledge_uid='inventory-kb'`).Scan(&count))
	if count != 2 {
		t.Fatal("stale page inserted rows", count)
	}
	// Force a database rejection after the first row: both rows and cursor roll back.
	_, err = q.Pool.Exec(ctx, `ALTER TABLE workbench_ingestion ADD CONSTRAINT discovery_test_reject CHECK (document <> 'reject')`)
	must(err)
	err = q.CommitDiscovery(ctx, changed, []connectors.Reference{{Key: "new", Revision: "v1"}, {Key: "reject", Revision: "v1"}}, "reject", 300)
	if err == nil {
		t.Fatal("injected database failure ignored")
	}
	must(q.Pool.QueryRow(ctx, `SELECT count(*) FROM workbench_ingestion WHERE document='new'`).Scan(&count))
	if count != 0 {
		t.Fatal("partial page persisted")
	}
	again, err := q.BeginDiscovery(ctx, "inventory-kb", "source", "config2")
	must(err)
	if again != changed {
		t.Fatal("failed transaction advanced checkpoint")
	}
	must(q.CommitDiscovery(ctx, changed, nil, "", 300))
	if _, err = q.BeginDiscovery(ctx, "inventory-kb", "source", "config2"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("interval bypassed", err)
	}
	_, err = q.Pool.Exec(ctx, `UPDATE workbench_discovery SET next_at=clock_timestamp()-interval '1 second'`)
	must(err)
	next, err := q.BeginDiscovery(ctx, "inventory-kb", "source", "config2")
	must(err)
	if next.Generation <= changed.Generation || next.Cursor != "" {
		t.Fatal("next inventory reused generation")
	}
	foreign := Queue{Pool: q.Pool, Tenant: "other"}
	if err = foreign.CommitDiscovery(ctx, next, nil, "", 300); !errors.Is(err, ErrDiscoveryChanged) {
		t.Fatal("cross-tenant commit", err)
	}
	// Completion never deletes old/unseen rows: absence is not authoritative ACL evidence.
	must(q.Pool.QueryRow(ctx, `SELECT count(*) FROM workbench_ingestion WHERE knowledge_uid='inventory-kb'`).Scan(&count))
	if count != 2 {
		t.Fatal("inventory completion removed documents")
	}
	scoped := Queue{Pool: q.Pool, Tenant: q.Tenant, KnowledgeUID: "different-kb"}
	if _, err = scoped.Claim(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("claim escaped knowledge scope", err)
	}
	if err = scoped.Enqueue(ctx, Key{"inventory-kb", "source", "foreign"}, "v1"); err == nil {
		t.Fatal("enqueue escaped knowledge scope")
	}
	scoped.KnowledgeUID = "inventory-kb"
	job, err := scoped.Claim(ctx)
	must(err)
	if job.KnowledgeUID != "inventory-kb" {
		t.Fatal("wrong knowledge claimed")
	}
	scoped.KnowledgeUID = "different-kb"
	if err = scoped.Check(ctx, job); !errors.Is(err, ErrLeaseLost) {
		t.Fatal("cross-knowledge lease check", err)
	}
	if err = scoped.Finish(ctx, job, true); !errors.Is(err, ErrLeaseLost) {
		t.Fatal("cross-knowledge acknowledgement", err)
	}
}
