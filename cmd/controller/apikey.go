package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tym83/cozyai/internal/controller/apikey"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/store"
	ctrl "sigs.k8s.io/controller-runtime"
)

var databaseFile = flag.String("database-file", "/etc/cozyai/credentials/database-url", "Database URL Secret file")
var pepperDir = flag.String("pepper-dir", "/etc/cozyai/pepper", "HMAC Secret directory")

func openDatabase() (*pgxpool.Pool, error) {
	b, err := os.ReadFile(*databaseFile)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(context.Background(), strings.TrimSpace(string(b)))
	if err != nil {
		return nil, err
	}
	if _, err = store.Migrate(context.Background(), pool, 0); err != nil && !errors.Is(err, store.ErrDatabaseAhead) {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func setupAPIKeys(mgr ctrl.Manager, opts core.Options) error {
	pool := opts.InventoryPool
	if pool == nil {
		return errors.New("controller database pool is required")
	}
	ring, err := keymaterial.LoadKeyring(*pepperDir)
	if err != nil {
		return err
	}
	r := &apikey.Reconciler{Client: mgr.GetClient(), Store: store.NewPGAPIKeys(pool), Ring: ring, Resolver: opts.Resolver}
	if err = r.SetupWithManager(mgr); err != nil {
		return err
	}
	return nil
}
