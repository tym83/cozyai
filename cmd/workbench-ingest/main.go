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

	"golang.org/x/sys/unix"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/ingestion"
	"github.com/tym83/cozyai/internal/workbench/worker"
	"github.com/tym83/cozyai/internal/workload"
)

func main() {
	if err := run(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "ingestion worker stopped")
		os.Exit(1)
	}
}

func run(args []string) error {
	options, err := parseArguments(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if options.probePath != "" {
		return probeProgress(ctx, options.probePath)
	}
	load := worker.Load
	if options.migrate {
		load = worker.LoadMigration
	}
	snapshot, err := load(options.config, options.credentials)
	if err != nil {
		return err
	}
	pool, err := worker.OpenDatabase(ctx, snapshot)
	if err != nil {
		return fmt.Errorf("workbench-ingest: open database: %w", err)
	}
	defer pool.Close()
	if options.migrate {
		migration, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if operationErr := (ingestion.Queue{Pool: pool, Tenant: snapshot.Config.Tenant}).Migrate(migration); operationErr != nil {
			return fmt.Errorf("workbench-ingest: migrate: %w", operationErr)
		}
		return nil
	}
	// No kubeconfig search or management-cluster fallback is available.
	cfg, err := rest.InClusterConfig()
	if err != nil || cfg.Insecure || !strings.HasPrefix(cfg.Host, "https://") {
		return worker.ErrConfig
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
	auditClient, err := audit.New(options.spool, snapshot.Config.AuditURL, token)
	if err != nil {
		return worker.ErrConfig
	}
	fd, err := unix.Open(filepath.Join(options.spool, ".writer.lock"), unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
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
	health := &worker.Progress{}
	runtime := worker.Runtime{Health: health, Diagnostic: func(stage string) {
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).WarnContext(ctx, "ingestion operation failed", "stage", stage)
	}, Snapshot: snapshot, Pool: pool, Resolver: resolver, Audit: auditClient, Current: func() (worker.Snapshot, error) { return worker.Load(options.config, options.credentials) }}
	if err = runWithProgress(ctx, health, runtime.Run); errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	if operationErr := err; operationErr != nil {
		return fmt.Errorf("workbench-ingest: run: %w", operationErr)
	}
	return nil
}

type localAppCluster struct{ cluster *workload.Cluster }

func (l localAppCluster) Resolve(_ context.Context, tenant string) (*workload.Cluster, error) {
	if l.cluster == nil || l.cluster.TenantNamespace != tenant || l.cluster.Kind != workload.KindAppCluster {
		return nil, worker.ErrConfig
	}
	return l.cluster, nil
}

type ingestionOptions struct {
	config, credentials, spool, probePath string
	migrate                               bool
}

func parseArguments(args []string) (ingestionOptions, error) {
	var options ingestionOptions
	flags := flag.NewFlagSet("workbench-ingest", flag.ContinueOnError)
	flags.StringVar(&options.config, "config", "/etc/workbench/ingestion.json", "Projected provider-approved ingestion configuration")
	flags.StringVar(&options.credentials, "credentials", "/etc/workbench/ingestion-credentials", "Projected workload-local credentials directory")
	flags.StringVar(&options.spool, "audit-dir", "/var/lib/workbench/audit", "Retained per-worker audit spool")
	flags.BoolVar(&options.migrate, "migrate", false, "Install organization runtime schema and exit")
	ready := flags.Bool("probe-ready", false, "Probe local worker readiness without loading credentials")
	live := flags.Bool("probe-live", false, "Probe local worker progress without loading credentials")
	if err := flags.Parse(args); err != nil {
		return options, fmt.Errorf("workbench-ingest: arguments: %w", err)
	}
	if (*ready && *live) || (options.migrate && (*ready || *live)) {
		return options, errors.New("incompatible ingestion modes")
	}
	if *ready {
		options.probePath = readinessPath
	}
	if *live {
		options.probePath = livenessPath
	}
	return options, nil
}
