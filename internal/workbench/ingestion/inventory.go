package ingestion

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/tym83/cozyai/internal/workbench/connectors"
)

type Discoverer interface {
	Discover(context.Context, string, int) ([]connectors.Reference, string, error)
}
type InventoryStore interface {
	BeginDiscovery(context.Context, string, string, string) (DiscoveryCheckpoint, error)
	CommitDiscovery(context.Context, DiscoveryCheckpoint, []connectors.Reference, string, int) error
}
type InventoryBinding struct {
	Revision        string
	IntervalSeconds int
	Source          Discoverer
}

// Inventory resolves provider-approved current source settings before and after
// fetching each page. A worker invokes Once repeatedly; progress survives restart.
type Inventory struct {
	Tenant, KnowledgeUID, Source string
	Store                        InventoryStore
	Resolve                      func(context.Context) (InventoryBinding, error)
}

var ErrInventory = errors.New("source inventory failed")

func (i Inventory) Once(ctx context.Context) (bool, error) {
	if i.Tenant == "" || i.KnowledgeUID == "" || i.Source == "" || i.Store == nil || i.Resolve == nil {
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
	refs, next, err := b.Source.Discover(ctx, c.Cursor, 1000)
	if err != nil {
		return true, ErrInventory
	}
	current, err := i.Resolve(ctx)
	if err != nil || current.Revision != b.Revision || current.IntervalSeconds != b.IntervalSeconds || current.Source == nil || ctx.Err() != nil {
		return true, ErrInventory
	}
	if err = i.Store.CommitDiscovery(ctx, c, refs, next, b.IntervalSeconds); err != nil {
		return true, ErrInventory
	}
	return true, nil
}
