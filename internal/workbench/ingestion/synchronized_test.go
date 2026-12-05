package ingestion

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tym83/cozyai/internal/workbench/connectors"
)

func TestSynchronizationScope(t *testing.T) {
	for _, tt := range []struct {
		name, tenant, knowledge, revision string
		sources                           []string
	}{
		{"unscoped", "bank", "", "config", []string{"source"}},
		{"tenant", "", "kb", "config", []string{"source"}},
		{"revision", "bank", "kb", "", []string{"source"}},
		{"empty", "bank", "kb", "config", nil},
		{"duplicate", "bank", "kb", "config", []string{"source", "source"}},
		{"invalid", "bank", "kb", "config", []string{"bad\x00source"}},
		{"long", "bank", "kb", "config", []string{strings.Repeat("a", 64)}},
		{"many", "bank", "kb", "config", make([]string, 65)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := Queue{Pool: &pgxpool.Pool{}, Tenant: tt.tenant, KnowledgeUID: tt.knowledge}
			if ready, err := q.Synchronized(t.Context(), tt.revision, tt.sources); ready || err == nil {
				t.Fatal("invalid synchronization scope accepted")
			}
		})
	}
}

// Uses the queue test's isolated Postgres schema; no production database access.
func testSynchronizedPostgres(t *testing.T, q Queue) {
	t.Helper()
	q.KnowledgeUID = "synchronization-kb"
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(scope Queue, revision string, sources []string, want bool) {
		t.Helper()
		ready, err := scope.Synchronized(ctx, revision, sources)
		must(err)
		if ready != want {
			t.Fatalf("synchronized=%v, want %v", ready, want)
		}
	}
	sources := []string{"first", "second"}
	check(q, "config", sources, false)
	for _, source := range sources {
		checkpoint, err := q.BeginDiscovery(ctx, q.KnowledgeUID, source, "config")
		must(err)
		check(q, "config", sources, false)
		must(q.CommitDiscovery(ctx, checkpoint, []connectors.Reference{{Key: "doc", Revision: "v1"}}, "", 300))
	}
	check(q, "config", sources, false) // Discovered is not processed.
	for range sources {
		job, err := q.Claim(ctx)
		must(err)
		check(q, "config", sources, false) // Active leases do not count as success.
		must(q.Finish(ctx, job, true))
	}
	check(q, "config", sources, true)
	check(q, "changed-config", sources, false)
	check(q, "config", append(sources, "missing"), false)
	foreign := q
	foreign.Tenant = "other-bank"
	check(foreign, "config", sources, false)
	foreign = q
	foreign.KnowledgeUID = "other-kb"
	check(foreign, "config", sources, false)
	_, err := q.Pool.Exec(ctx, `UPDATE workbench_ingestion SET state='failed' WHERE knowledge_uid=$1 AND source='first'`, q.KnowledgeUID)
	must(err)
	check(q, "config", sources, false)
	_, err = q.Pool.Exec(ctx, `UPDATE workbench_ingestion SET state='complete' WHERE knowledge_uid=$1`, q.KnowledgeUID)
	must(err)
	_, err = q.Pool.Exec(ctx, `UPDATE workbench_discovery SET next_at=statement_timestamp() WHERE knowledge_uid=$1 AND source='first'`, q.KnowledgeUID)
	must(err)
	check(q, "config", sources, false)
}
