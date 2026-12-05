package ingestion

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/tym83/cozyai/internal/workbench/connectors"
)

type inventoryFixture struct {
	c                              DiscoveryCheckpoint
	beginErr, sourceErr, commitErr error
	commits, discoveries           int
}

func (f *inventoryFixture) BeginDiscovery(context.Context, string, string, string) (DiscoveryCheckpoint, error) {
	return f.c, f.beginErr
}

func (f *inventoryFixture) CommitDiscovery(_ context.Context, _ DiscoveryCheckpoint, refs []connectors.Reference, next string, interval int) error {
	f.commits++
	if len(refs) != 1 || next != "next" || interval != 300 {
		return errors.New("wrong page")
	}
	return f.commitErr
}

func (f *inventoryFixture) Discover(_ context.Context, after string, limit int) ([]connectors.Reference, string, error) {
	f.discoveries++
	if after != "cursor" || limit != 1000 {
		return nil, "", errors.New("wrong bounds")
	}
	return []connectors.Reference{{Key: "document", Revision: "v1"}}, "next", f.sourceErr
}

func TestInventory(t *testing.T) {
	for _, name := range []string{"success", "not-due", "foreign", "source-error", "config-change", "commit-error", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			f := &inventoryFixture{c: DiscoveryCheckpoint{Tenant: "bank", KnowledgeUID: "kb", Source: "source", Revision: "config", Cursor: "cursor", Generation: 1}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			i := Inventory{Audit: &auditFixture{}, Tenant: "bank", KnowledgeUID: "kb", Source: "source", Store: f, Resolve: func(context.Context) (InventoryBinding, error) {
				calls++
				revision := "config"
				if name == "config-change" && calls > 1 {
					revision = "new"
				}
				if name == "cancelled" && calls > 1 {
					cancel()
				}
				return InventoryBinding{Revision: revision, IntervalSeconds: 300, Source: f}, nil
			}}
			switch name {
			case "not-due":
				f.beginErr = pgx.ErrNoRows
			case "foreign":
				f.c.Tenant = "other"
			case "source-error":
				f.sourceErr = errors.New("SECRET source content")
			case "commit-error":
				f.commitErr = errors.New("SECRET database error")
			}
			_, err := i.Once(ctx)
			good := name == "success" || name == "not-due"
			if good && err != nil || !good && !errors.Is(err, ErrInventory) {
				t.Fatal(err)
			}
			want := 0
			if name == "success" || name == "commit-error" {
				want = 1
			}
			if f.commits != want {
				t.Fatal("unexpected checkpoint commit", f.commits)
			}
			if (name == "not-due" || name == "foreign") && f.discoveries != 0 {
				t.Fatal("unauthorized discovery")
			}
		})
	}
}
