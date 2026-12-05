// Command workbench-ingest runs only in the organization's AppCluster. All
// settings are projected Kubernetes configuration and workload-local Secrets.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/ingestion"
	"github.com/tym83/cozyai/internal/workbench/worker"
	"github.com/tym83/cozyai/internal/workload"
	"golang.org/x/sys/unix"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ingestion worker stopped")
		os.Exit(1)
	}
}
func run() error {
	path := flag.String("config", "/etc/workbench/ingestion.json", "Projected provider-approved ingestion configuration")
	credentials := flag.String("credentials", "/etc/workbench/ingestion-credentials", "Projected workload-local credentials directory")
	spool := flag.String("audit-dir", "/var/lib/workbench/audit", "Retained per-worker audit spool")
	migrate := flag.Bool("migrate", false, "Install organization runtime schema and exit")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	load := worker.Load
	if *migrate {
		load = worker.LoadMigration
	}
	snapshot, err := load(*path, *credentials)
	if err != nil {
		return err
	}
	// No kubeconfig search or management-cluster fallback is available.
	cfg, err := rest.InClusterConfig()
	if err != nil || cfg.Insecure || !strings.HasPrefix(cfg.Host, "https://") {
		return worker.ErrConfig
	}
	pool, err := worker.OpenDatabase(ctx, snapshot)
	if err != nil {
		return err
	}
	defer pool.Close()
	if *migrate {
		migration, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		return (ingestion.Queue{Pool: pool, Tenant: snapshot.Config.Tenant}).Migrate(migration)
	}
	cl, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		return worker.ErrConfig
	}
	resolver := localAppCluster{cluster: &workload.Cluster{Kind: workload.KindAppCluster, TenantNamespace: snapshot.Config.Tenant, Name: "organization-appcluster", Config: cfg, Client: cl}}
	token := strings.TrimSpace(string(snapshot.Secrets["audit-token"]))
	if token == "" || len(token) > 8192 || strings.ContainsAny(token, "\r\n\x00") {
		return worker.ErrConfig
	}
	auditClient, err := audit.New(*spool, snapshot.Config.AuditURL, token)
	if err != nil {
		return worker.ErrConfig
	}
	fd, err := unix.Open(filepath.Join(*spool, ".writer.lock"), unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return worker.ErrConfig
	}
	defer unix.Close(fd)
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return errors.New("audit spool has another writer")
	}
	delivery, cancelDelivery := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = auditClient.Run(delivery) }()
	defer func() { cancelDelivery(); <-done }()
	runtime := worker.Runtime{Diagnostic: func(stage string) { slog.Warn("ingestion operation failed", slog.String("stage", stage)) }, Snapshot: snapshot, Pool: pool, Resolver: resolver, Audit: auditClient, Current: func() (worker.Snapshot, error) { return worker.Load(*path, *credentials) }}
	if err = runtime.Run(ctx); errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return err
}

type localAppCluster struct{ cluster *workload.Cluster }

func (l localAppCluster) Resolve(_ context.Context, tenant string) (*workload.Cluster, error) {
	if l.cluster == nil || l.cluster.TenantNamespace != tenant || l.cluster.Kind != workload.KindAppCluster {
		return nil, worker.ErrConfig
	}
	return l.cluster, nil
}
