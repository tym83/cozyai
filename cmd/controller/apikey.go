package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/jackc/pgx/v5/pgxpool"
	ctrl "sigs.k8s.io/controller-runtime"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/apikey"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/orgpolicy"
	"github.com/tym83/cozyai/internal/store"
)

var (
	databaseFile = flag.String("database-file", "/etc/cozyai/credentials/database-url", "Database URL Secret file")
	pepperDir    = flag.String("pepper-dir", "/etc/cozyai/pepper", "HMAC Secret directory")
)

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
	policy := &orgpolicy.Evaluator{Reader: mgr.GetAPIReader(), Issuance: true}
	r := &apikey.Reconciler{ValidateKey: func(ctx context.Context, tenant string, spec ai.APIKeySpec) error {
		p, err := policy.Load(ctx, tenant)
		if err != nil {
			return fmt.Errorf("load organization policy: %w", err)
		}
		if p == nil {
			return nil
		}
		router := &routing.Router{Client: mgr.GetClient(), ProviderTenant: opts.ProviderNamespace}
		var config corev1.ConfigMap
		err = mgr.GetAPIReader().Get(ctx, client.ObjectKey{Namespace: opts.ControllerNamespace, Name: "cozyai-gateway"}, &config)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil {
			var settings struct {
				External []routing.External `json:"external"`
				Regions  []string           `json:"regions"`
			}
			if err := json.Unmarshal([]byte(config.Data["config.json"]), &settings); err != nil {
				return fmt.Errorf("decode gateway routing: %w", err)
			}
			router.Externals, router.AllowedRegions = settings.External, settings.Regions
		}
		return policy.ValidateKey(ctx, tenant, spec, router)
	}, Client: mgr.GetClient(), Store: store.NewPGAPIKeys(pool), Ring: ring, Resolver: opts.Resolver}
	if err = r.SetupWithManager(mgr); err != nil {
		return err
	}
	return nil
}
