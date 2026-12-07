package ingestion

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/tym83/cozyai/internal/workbench/connectors"
)

// Discoverer returns bounded lexical pages of immutable source references.
type Discoverer interface {
	Discover(context.Context, string, int) ([]connectors.Reference, string, error)
}

// InventoryStore atomically persists source pages and their checkpoints.
type InventoryStore interface {
	BeginDiscovery(context.Context, string, string, string) (DiscoveryCheckpoint, error)
	CommitDiscovery(context.Context, DiscoveryCheckpoint, []connectors.Reference, string, int) error
}

type inventoryRestarter interface {
	RestartDiscovery(context.Context, DiscoveryCheckpoint) error
}

// InventoryBinding binds discovery to a current provider configuration revision.
type InventoryBinding struct {
	AISystem        string
	Revision        string
	IntervalSeconds int
	Source          Discoverer
}

// Inventory resolves provider-approved current source settings before and after
// fetching each page. A worker invokes Once repeatedly; progress survives restart.
type Inventory struct {
	Audit                        AuditSink
	Tenant, KnowledgeUID, Source string
	Store                        InventoryStore
	Resolve                      func(context.Context) (InventoryBinding, error)
}

// ErrInventory is a content-free source inventory failure.
var ErrInventory = errors.New("source inventory failed")

// Once discovers and commits at most one bounded source page.
func (i Inventory) Once(ctx context.Context) (bool, error) {
	if i.Tenant == "" || i.KnowledgeUID == "" || i.Source == "" || i.Store == nil || i.Resolve == nil || i.Audit == nil {
		return false, ErrInventory
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	b, err := i.Resolve(ctx)
	if err != nil || b.Revision == "" || b.Source == nil || b.IntervalSeconds < 30 || b.IntervalSeconds > 600 {
		return false, ErrInventory
	}
	c, err := i.Store.BeginDiscovery(ctx, i.KnowledgeUID, i.Source, b.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || c.Tenant != i.Tenant || c.KnowledgeUID != i.KnowledgeUID || c.Source != i.Source || c.Revision != b.Revision {
		return false, ErrInventory
	}
	record := ingestionAudit{sink: i.Audit, aiSystem: b.AISystem, job: Job{Tenant: i.Tenant, Key: Key{KnowledgeUID: i.KnowledgeUID, Source: i.Source, Document: inventoryIdentity}, Attempt: uuid.NewString()}}
	if record.append(inventoryIdentity) != nil || ctx.Err() != nil {
		return true, ErrInventory
	}
	currentBefore, e := i.Resolve(ctx)
	if e != nil || currentBefore.Revision != b.Revision {
		return true, ErrInventory
	}
	refs, next, sourceErr := b.Source.Discover(ctx, c.Cursor, 1000)
	current, err := i.Resolve(ctx)
	if err != nil || current.Revision != b.Revision || current.IntervalSeconds != b.IntervalSeconds || current.Source == nil || ctx.Err() != nil {
		return true, ErrInventory
	}
	if errors.Is(sourceErr, connectors.ErrCursorExpired) && c.Cursor != "" {
		restarter, ok := i.Store.(inventoryRestarter)
		if !ok || record.append("cursor_expired") != nil || restarter.RestartDiscovery(ctx, c) != nil {
			return true, ErrInventory
		}
		return true, nil
	}
	if sourceErr != nil {
		return true, ErrInventory
	}
	if err = i.Store.CommitDiscovery(ctx, c, refs, next, b.IntervalSeconds); err != nil {
		return true, ErrInventory
	}
	return true, nil
}
