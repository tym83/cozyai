// Command meter-agent captures workload intervals into a persistent local spool.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/go-logr/logr"

	"github.com/tym83/cozyai/internal/telemetry"
	"github.com/tym83/cozyai/internal/security"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/tym83/cozyai/internal/meteragent"
	"github.com/tym83/cozyai/internal/version"
)

type leaderRun struct{ run func(context.Context) error }

func (l leaderRun) NeedLeaderElection() bool        { return true }
func (l leaderRun) Start(ctx context.Context) error { return l.run(ctx) }
func main() {
	security.Startup()
	shutdown, telemetryErr := telemetry.Start("meter-agent")
	if telemetryErr != nil {
		fmt.Fprintln(os.Stderr, telemetryErr)
		os.Exit(1)
	}
	defer shutdown()
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if err := run(); err != nil {
		slog.Error("meter-agent stopped", "error", err)
		shutdown()
		os.Exit(1)
	}
}

func run() error {
	namespace := flag.String("namespace", "cozy-ai-system", "Agent namespace")
	cluster := flag.String("cluster", "", "Workload cluster identity")
	tenant := flag.String("tenant", "", "Management tenant namespace")
	endpoint := flag.String("meter-url", "", "Public HTTPS ingest URL")
	token := flag.String("token-file", "/var/run/meter-token/token", "Mounted per-cluster token")
	spoolPath := flag.String("spool", "/var/lib/meter/spool.json", "Persistent journal path")
	checkpoint := flag.Duration("checkpoint", time.Minute, "Checkpoint interval")
	billPull := flag.Bool("bill-pull", false, "Charge from pod start, including image pull")
	probe := flag.String("probe-addr", ":8081", "Health probe address")
	metricsAddr := flag.String("metrics-addr", ":8082", "Metrics address")
	show := flag.Bool("version", false, "Print version")
	flag.Parse()
	if *show {
		fmt.Println("meter-agent", version.Version)
		return nil
	}
	if *cluster == "" || *tenant == "" || *endpoint == "" || *checkpoint <= 0 {
		return fmt.Errorf("cluster, tenant, meter-url and positive checkpoint are required")
	}
	cfg, err := ctrl.GetConfig()
	if err == nil {
		cfg, err = security.HardenKubernetesConfig(cfg)
	}
	if err != nil {
		return err
	}
	cfg.Timeout = 30 * time.Second
	k, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	d, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{LeaderElection: true, LeaderElectionID: "cozyai-meter-agent", LeaderElectionNamespace: *namespace, LeaderElectionReleaseOnCancel: true, HealthProbeBindAddress: *probe, Metrics: metrics.Options{BindAddress: *metricsAddr}})
	if err != nil {
		return err
	}
	if err = mgr.Add(leaderRun{run: func(ctx context.Context) error {
		spool, err := meteragent.Open(*spoolPath)
		if err != nil {
			return err
		}
		a := &meteragent.Agent{Spool: spool, Sender: &meteragent.HTTPSender{URL: *endpoint, TokenFile: *token}, Cluster: *cluster, Tenant: *tenant, Checkpoint: *checkpoint, BillPull: *billPull}
		return a.Run(ctx, k, d)
	}}); err != nil {
		return err
	}
	if err = mgr.AddHealthzCheck("health", healthz.Ping); err != nil {
		return err
	}
	if err = mgr.AddReadyzCheck("ready", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}
