// Command controller runs management-cluster reconcilers.
package main

import (
	"errors"
	"flag"
	"github.com/jackc/pgx/v5/pgxpool"
	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/apikey"
	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/workload"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"log/slog"
	"os"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"strings"
)

func main() {
	db := flag.String("database-file", "/etc/cozyai/credentials/database-url", "Database URL Secret file")
	pepper := flag.String("pepper-dir", "/etc/cozyai/pepper", "HMAC Secret directory")
	namespace := flag.String("namespace", "cozy-ai", "Leader election namespace")
	flag.Parse()
	if err := run(*db, *pepper, *namespace); err != nil {
		slog.Error("controller stopped", "error", err)
		os.Exit(1)
	}
}
func run(databaseFile, pepperDir, namespace string) error {
	ctx := ctrl.SetupSignalHandler()
	b, err := os.ReadFile(databaseFile)
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, strings.TrimSpace(string(b)))
	if err != nil {
		return err
	}
	defer pool.Close()
	if _, err = store.Migrate(ctx, pool, 0); err != nil && !errors.Is(err, store.ErrDatabaseAhead) {
		return err
	}
	ring, err := keymaterial.LoadKeyring(pepperDir)
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	_ = core.AddToScheme(scheme)
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, LeaderElection: true, LeaderElectionID: "cozyai-controller", LeaderElectionNamespace: namespace, HealthProbeBindAddress: ":8081", Metrics: server.Options{BindAddress: ":8090"}})
	if err != nil {
		return err
	}
	r := &apikey.Reconciler{Client: mgr.GetClient(), Store: store.NewPGAPIKeys(pool), Ring: ring, Resolver: &workload.SecretResolver{Management: mgr.GetAPIReader(), Scheme: scheme}}
	if err = r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err = mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err = mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctx)
}
