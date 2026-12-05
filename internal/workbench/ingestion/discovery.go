package ingestion

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/tym83/cozyai/internal/workbench/connectors"
)

const discoverySchema = `CREATE TABLE IF NOT EXISTS workbench_discovery (
 tenant text NOT NULL, knowledge_uid text NOT NULL, source text NOT NULL,
 revision text NOT NULL, generation bigint NOT NULL DEFAULT 1 CHECK (generation > 0),
 cursor text NOT NULL DEFAULT '', complete boolean NOT NULL DEFAULT false,
 next_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY (tenant,knowledge_uid,source)
)`

// ErrDiscoveryChanged rejects stale or invalid inventory checkpoints.
var ErrDiscoveryChanged = errors.New("discovery checkpoint changed")

// DiscoveryCheckpoint contains only source inventory progress. Revision binds the
// inventory to current Kubernetes configuration, never to cached permissions.
type DiscoveryCheckpoint struct {
	Tenant, KnowledgeUID, Source, Revision, Cursor string
	Generation                                     int64
}

// BeginDiscovery returns a resumable checkpoint, or pgx.ErrNoRows when the next
// full inventory is not due. Concurrent callers may fetch the same page; only one
// can commit it. A configuration change starts a new generation immediately.
func (q Queue) BeginDiscovery(ctx context.Context, knowledge, source, revision string) (DiscoveryCheckpoint, error) {
	var c DiscoveryCheckpoint
	if !q.valid(Key{knowledge, source, inventoryIdentity}, revision) {
		return c, errors.New("invalid discovery identity")
	}
	err := q.Pool.QueryRow(ctx, `INSERT INTO workbench_discovery (tenant,knowledge_uid,source,revision)
 VALUES ($1,$2,$3,$4) ON CONFLICT (tenant,knowledge_uid,source) DO UPDATE SET
 generation=CASE WHEN workbench_discovery.revision<>EXCLUDED.revision OR workbench_discovery.complete THEN workbench_discovery.generation+1 ELSE workbench_discovery.generation END,
 cursor=CASE WHEN workbench_discovery.revision<>EXCLUDED.revision OR workbench_discovery.complete THEN '' ELSE workbench_discovery.cursor END,
 complete=false,revision=EXCLUDED.revision
 WHERE workbench_discovery.revision<>EXCLUDED.revision OR NOT workbench_discovery.complete OR workbench_discovery.next_at<=clock_timestamp()
 RETURNING tenant,knowledge_uid,source,revision,cursor,generation`, q.Tenant, knowledge, source, revision).Scan(&c.Tenant, &c.KnowledgeUID, &c.Source, &c.Revision, &c.Cursor, &c.Generation)
	if operationErr := err; operationErr != nil {
		return c, fmt.Errorf("discovery: scan: %w", operationErr)
	}
	return c, nil
}

// CommitDiscovery atomically enqueues a lexical source page and advances its
// checkpoint. Empty next means a complete inventory, not permission to delete
// unseen documents. The next full scan is scheduled using database time.
func (q Queue) CommitDiscovery(ctx context.Context, c DiscoveryCheckpoint, refs []connectors.Reference, next string, intervalSeconds int) error {
	if c.Tenant != q.Tenant || !q.valid(Key{c.KnowledgeUID, c.Source, inventoryIdentity}, c.Revision) || c.Generation < 1 || len(refs) > 1000 || intervalSeconds < 30 || intervalSeconds > 600 || !validCursor(c.Cursor) || !validCursor(next) {
		return ErrDiscoveryChanged
	}
	previous := c.Cursor
	for _, ref := range refs {
		if !q.valid(Key{c.KnowledgeUID, c.Source, ref.Key}, ref.Revision) || ref.Key <= previous {
			return ErrDiscoveryChanged
		}
		previous = ref.Key
	}
	// Unsupported files may advance next beyond the last supported reference.
	if next != "" && (next <= c.Cursor || next < previous) {
		return ErrDiscoveryChanged
	}
	tx, err := q.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("discovery: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var valid bool
	err = tx.QueryRow(ctx, `SELECT true FROM workbench_discovery WHERE tenant=$1 AND knowledge_uid=$2 AND source=$3 AND revision=$4 AND generation=$5 AND cursor=$6 AND NOT complete FOR UPDATE`, q.Tenant, c.KnowledgeUID, c.Source, c.Revision, c.Generation, c.Cursor).Scan(&valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDiscoveryChanged
	}
	if err != nil {
		return fmt.Errorf("discovery: scan: %w", err)
	}
	for _, ref := range refs {
		if err = q.enqueueRow(ctx, tx, Key{c.KnowledgeUID, c.Source, ref.Key}, ref.Revision); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE workbench_discovery SET cursor=$4,complete=$5,next_at=clock_timestamp()+make_interval(secs=>$6) WHERE tenant=$1 AND knowledge_uid=$2 AND source=$3`, q.Tenant, c.KnowledgeUID, c.Source, next, next == "", intervalSeconds)
	if err != nil {
		return fmt.Errorf("discovery: exec: %w", err)
	}
	if operationErr := tx.Commit(ctx); operationErr != nil {
		return fmt.Errorf("discovery: commit: %w", operationErr)
	}
	return nil
}

func validCursor(s string) bool {
	return len(s) <= 2048 && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// RestartDiscovery fences an expired remote cursor without deleting committed
// source jobs or granting document access. A stale worker cannot reset a newer
// configuration/generation or a checkpoint advanced by a concurrent worker.
func (q Queue) RestartDiscovery(ctx context.Context, c DiscoveryCheckpoint) error {
	if c.Tenant != q.Tenant || !q.valid(Key{c.KnowledgeUID, c.Source, inventoryIdentity}, c.Revision) || c.Generation < 1 || c.Cursor == "" || !validCursor(c.Cursor) {
		return ErrDiscoveryChanged
	}
	result, err := q.Pool.Exec(ctx, `UPDATE workbench_discovery SET generation=generation+1,cursor='',complete=false,next_at=clock_timestamp() WHERE tenant=$1 AND knowledge_uid=$2 AND source=$3 AND revision=$4 AND generation=$5 AND cursor=$6 AND NOT complete`, q.Tenant, c.KnowledgeUID, c.Source, c.Revision, c.Generation, c.Cursor)
	if err != nil {
		return fmt.Errorf("discovery: restart: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrDiscoveryChanged
	}
	return nil
}
