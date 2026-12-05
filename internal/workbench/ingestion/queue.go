// Package ingestion owns organization-local durable source synchronization state.
// Configuration, source credentials, content and ACL grants are never queue data.
package ingestion

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrLeaseLost rejects expired, foreign or superseded attempts.
var ErrLeaseLost = errors.New("ingestion lease lost")

const (
	// LeaseDuration is the fixed database-clock lifetime of an ingestion claim.
	LeaseDuration = 5 * time.Minute
	// MaxAttempts bounds retries before a failed row requires a new synchronization.
	MaxAttempts = 8
)

type (
	// Key identifies a source-local document within a knowledge CR UID.
	Key struct{ KnowledgeUID, Source, Document string }
	// Job contains metadata for one leased synchronization attempt.
	Job struct {
		Tenant string
		Key
		Revision   string
		Generation int64
		Attempt    string
		Attempts   int
	}
)

// Queue connects only to the organization's runtime database. Tenant remains a
// mandatory predicate even when each organization has its own database.
type Queue struct {
	Pool   *pgxpool.Pool
	Tenant string
	// KnowledgeUID optionally confines a per-knowledge worker to its CR identity.
	KnowledgeUID string
}

func (q Queue) valid(k Key, revision string) bool {
	for _, s := range []string{q.Tenant, k.KnowledgeUID, k.Source, k.Document, revision} {
		if s == "" || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
			return false
		}
	}
	return q.Pool != nil && (q.KnowledgeUID == "" || q.KnowledgeUID == k.KnowledgeUID) && len(q.Tenant) <= 253 && len(k.KnowledgeUID) <= 128 && len(k.Source) <= 63 && len(k.Document) <= 2048 && len(revision) <= 512
}

// Migrate is run by an explicit organization migration Job, not by reader pods.
// A transaction advisory lock serializes concurrent installation; schema evolution must
// use numbered migrations rather than silently replacing this schema.
func (q Queue) Migrate(ctx context.Context) error {
	if q.Pool == nil || q.Tenant == "" {
		return errors.New("organization queue configuration required")
	}
	tx, err := q.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("queue: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(74398931)`); err != nil {
		return fmt.Errorf("queue: exec: %w", err)
	}
	_, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS workbench_ingestion (
 tenant text NOT NULL, knowledge_uid text NOT NULL, source text NOT NULL, document text NOT NULL,
 revision text NOT NULL, generation bigint NOT NULL DEFAULT 1,
 state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','complete','failed')),
 attempt uuid, lease_until timestamptz, attempts integer NOT NULL DEFAULT 0,
 available_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY (tenant,knowledge_uid,source,document),
 CHECK ((attempt IS NULL) = (lease_until IS NULL)),
 CHECK (attempts >= 0 AND attempts <= 8), CHECK (generation > 0)
 )`)
	if err != nil {
		return fmt.Errorf("queue: exec: %w", err)
	}
	if _, err = tx.Exec(ctx, discoverySchema); err != nil {
		return fmt.Errorf("queue: exec: %w", err)
	}
	if operationErr := tx.Commit(ctx); operationErr != nil {
		return fmt.Errorf("queue: commit: %w", operationErr)
	}
	return nil
}

// Enqueue coalesces repeated pending notifications. A new revision or completed
// synchronization creates a new generation. An active lease is retained until
// its deadline, preventing a notification from immediately starting a second
// worker. Superseded workers can no longer acknowledge or reschedule the row.
func (q Queue) Enqueue(ctx context.Context, k Key, revision string) error {
	if !q.valid(k, revision) {
		return errors.New("invalid ingestion identity")
	}
	return q.enqueueRow(ctx, q.Pool, k, revision)
}

type executor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func (q Queue) enqueueRow(ctx context.Context, db executor, k Key, revision string) error {
	_, err := db.Exec(ctx, `INSERT INTO workbench_ingestion (tenant,knowledge_uid,source,document,revision)
 VALUES ($1,$2,$3,$4,$5) ON CONFLICT (tenant,knowledge_uid,source,document) DO UPDATE SET
 generation=CASE WHEN workbench_ingestion.revision=EXCLUDED.revision AND workbench_ingestion.state='pending' THEN workbench_ingestion.generation ELSE workbench_ingestion.generation+1 END,
 attempts=CASE WHEN workbench_ingestion.revision=EXCLUDED.revision AND workbench_ingestion.state='pending' THEN workbench_ingestion.attempts ELSE 0 END,
 available_at=CASE WHEN workbench_ingestion.revision=EXCLUDED.revision AND workbench_ingestion.state='pending' THEN workbench_ingestion.available_at ELSE clock_timestamp() END,
 revision=EXCLUDED.revision,state='pending',updated_at=clock_timestamp()`, q.Tenant, k.KnowledgeUID, k.Source, k.Document, revision)
	if operationErr := err; operationErr != nil {
		return fmt.Errorf("queue: exec: %w", operationErr)
	}
	return nil
}

// Claim atomically locks one due row. PostgreSQL time is authoritative; worker
// clock skew cannot extend a lease. No worker-supplied lease duration is accepted.
func (q Queue) Claim(ctx context.Context) (Job, error) {
	var j Job
	if q.Pool == nil || q.Tenant == "" {
		return j, errors.New("organization queue configuration required")
	}
	err := q.Pool.QueryRow(ctx, `WITH exhausted AS (
 UPDATE workbench_ingestion SET state='failed',attempt=NULL,lease_until=NULL,updated_at=clock_timestamp()
 WHERE tenant=$1 AND ($3='' OR knowledge_uid=$3) AND state='pending' AND attempts>=8 AND lease_until<=clock_timestamp()
 RETURNING document
 ), candidate AS (
 SELECT tenant,knowledge_uid,source,document FROM workbench_ingestion
 WHERE tenant=$1 AND ($3='' OR knowledge_uid=$3) AND state='pending' AND attempts<8 AND available_at<=clock_timestamp()
 AND (lease_until IS NULL OR lease_until<=clock_timestamp())
 ORDER BY available_at,knowledge_uid,source,document FOR UPDATE SKIP LOCKED LIMIT 1
 ) UPDATE workbench_ingestion AS w SET attempt=$2,lease_until=clock_timestamp()+interval '5 minutes',
 attempts=w.attempts+1,updated_at=clock_timestamp() FROM candidate c
 WHERE (w.tenant,w.knowledge_uid,w.source,w.document)=(c.tenant,c.knowledge_uid,c.source,c.document)
 RETURNING w.tenant,w.knowledge_uid,w.source,w.document,w.revision,w.generation,w.attempt::text,w.attempts`, q.Tenant, uuid.NewString(), q.KnowledgeUID).Scan(&j.Tenant, &j.KnowledgeUID, &j.Source, &j.Document, &j.Revision, &j.Generation, &j.Attempt, &j.Attempts)
	if operationErr := err; operationErr != nil {
		return j, fmt.Errorf("queue: scan: %w", operationErr)
	}
	return j, nil
}

// Check is required before side effects, but is not a transaction with Qdrant.
// A worker must cancel work before the lease deadline, re-read source versions
// and ACLs, and preserve the original ACL timestamp on every index write. This
// queue alone cannot fence an already in-flight external request.
func (q Queue) Check(ctx context.Context, j Job) error {
	if j.Tenant != q.Tenant || !q.valid(j.Key, j.Revision) || j.Generation < 1 {
		return ErrLeaseLost
	}
	var valid bool
	err := q.Pool.QueryRow(ctx, `SELECT true FROM workbench_ingestion WHERE tenant=$1 AND knowledge_uid=$2 AND source=$3 AND document=$4 AND generation=$5 AND attempt::text=$6 AND lease_until>clock_timestamp() AND state='pending'`, q.Tenant, j.KnowledgeUID, j.Source, j.Document, j.Generation, j.Attempt).Scan(&valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLeaseLost
	}
	if operationErr := err; operationErr != nil {
		return fmt.Errorf("queue: scan: %w", operationErr)
	}
	return nil
}

// Finish acknowledges only the claimed generation. Failure schedules a bounded
// retry without retaining error text (which may contain source content/secrets).
// Exhausted rows require a new synchronization request; they are not discarded.
func (q Queue) Finish(ctx context.Context, j Job, success bool) error {
	if j.Tenant != q.Tenant || !q.valid(j.Key, j.Revision) || j.Generation < 1 {
		return ErrLeaseLost
	}
	tag, err := q.Pool.Exec(ctx, `UPDATE workbench_ingestion SET
 state=CASE WHEN $7 THEN 'complete' WHEN attempts>=8 THEN 'failed' ELSE 'pending' END,
 available_at=clock_timestamp()+make_interval(secs=>LEAST(300,power(2,attempts)::integer)),
 attempt=NULL,lease_until=NULL,updated_at=clock_timestamp()
 WHERE tenant=$1 AND knowledge_uid=$2 AND source=$3 AND document=$4 AND generation=$5 AND attempt::text=$6 AND lease_until>clock_timestamp() AND state='pending'`, q.Tenant, j.KnowledgeUID, j.Source, j.Document, j.Generation, j.Attempt, success)
	if err != nil {
		return fmt.Errorf("queue: exec: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrLeaseLost
	}
	return nil
}
