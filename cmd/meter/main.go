// Command meter serves authenticated metering APIs and elects one enforcement leader.
package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/tym83/cozyai/internal/security"
	"github.com/tym83/cozyai/internal/telemetry"

	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	api "github.com/tym83/cozyai/api/v1alpha1"
	platformhealth "github.com/tym83/cozyai/internal/health"
	"github.com/tym83/cozyai/internal/meter"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/version"
)

func main() {
	security.Startup()
	shutdown, telemetryErr := telemetry.Start("meter")
	if telemetryErr != nil {
		fmt.Fprintln(os.Stderr, telemetryErr)
		os.Exit(1)
	}
	defer shutdown()
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if err := run(); err != nil {
		slog.Error("meter stopped", "error", err)
		shutdown()
		os.Exit(1)
	}
}

func run() error {
	namespace := flag.String("namespace", "cozy-ai", "Namespace of credentials and leader lease")
	public := flag.String("public-addr", ":8080", "Billing API address")
	internal := flag.String("internal-addr", ":8090", "Agent ingest and admission API address")
	probe := flag.String("probe-addr", ":8081", "Health probe address")
	metricsAddr := flag.String("metrics-addr", ":8082", "Prometheus address")
	billingGroup := flag.String("billing-group", "billing", "TokenReview group allowed to manage billing")
	users := flag.String("internal-users", "system:serviceaccount:cozy-ai:cozyai-controller,system:serviceaccount:cozy-ai:cozyai-gateway,system:serviceaccount:cozy-ai:cozyai-serverless,system:serviceaccount:cozy-ai:cozyai-sandbox-api", "Comma-separated internal ServiceAccount usernames")
	interval := flag.Duration("evaluation-interval", 10*time.Second, "Enforcement cadence (maximum 30s)")
	sink := flag.String("cloudevents-sink", "", "Optional HTTPS CloudEvents sink")
	webhookCert := flag.String("webhook-cert-dir", "", "TLS certificate directory; enables admission webhook on :9443")
	show := flag.Bool("version", false, "Print version")
	flag.Parse()
	if *show {
		fmt.Println("meter", version.Version)
		return nil
	}
	if *interval <= 0 || *interval > 30*time.Second {
		return fmt.Errorf("evaluation interval must be within (0,30s]")
	}
	if *sink != "" && !strings.HasPrefix(*sink, "https://") {
		return fmt.Errorf("CloudEvents sink must use HTTPS")
	}
	ctx := ctrl.SetupSignalHandler()
	cfg, err := ctrl.GetConfig()
	if err == nil {
		cfg, err = security.HardenKubernetesConfig(cfg)
	}
	if err != nil {
		return err
	}
	cfg.Timeout = 30 * time.Second
	pool, err := pgxpool.New(ctx, os.Getenv("COZYAI_PG_DSN"))
	if err != nil {
		return err
	}
	defer pool.Close()
	if _, err = store.Migrate(ctx, pool, 0); err != nil && !errors.Is(err, store.ErrDatabaseAhead) {
		return err
	}
	scheme := runtime.NewScheme()
	if err = api.AddToScheme(scheme); err != nil {
		return err
	}
	options := ctrl.Options{Scheme: scheme, LeaderElection: true, LeaderElectionID: "cozyai-meter", LeaderElectionNamespace: *namespace, LeaderElectionReleaseOnCancel: true, HealthProbeBindAddress: "0", Metrics: metrics.Options{BindAddress: *metricsAddr}}
	if *webhookCert != "" {
		options.WebhookServer = webhook.NewServer(webhook.Options{Port: 9443, CertDir: *webhookCert, TLSOpts: []func(*tls.Config){security.ApplyTLSConfig}})
	}
	mgr, err := ctrl.NewManager(cfg, options)
	if err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	// Core Secrets are registered in the separate authentication client scheme.
	authClient, err := client.New(cfg, client.Options{})
	if err != nil {
		return err
	}
	config := &meter.Kubernetes{Client: c, Recorder: mgr.GetEventRecorder("cozyai-meter")}
	service := &meter.Service{Store: &store.PGMeter{Pool: pool}, Config: config}
	auth := &meter.KubeAuth{Client: authClient, Kubernetes: kube, Namespace: *namespace, HMACKey: []byte(os.Getenv("COZYAI_METER_HMAC_KEY")), BillingGroup: *billingGroup, InternalUsers: strings.Split(*users, ",")}
	if *webhookCert != "" {
		mgr.GetWebhookServer().Register("/validate-workload", meter.Webhook{Service: service})
	}
	handler := &meter.HTTP{Service: service, Auth: auth}
	// Public and internal listeners expose only their own route families.
	publicHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
	internalHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/internal/") {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
	for _, server := range []meter.Server{{Addr: *public, Handler: publicHandler}, {Addr: *internal, Handler: internalHandler}} {
		if err = mgr.Add(server); err != nil {
			return err
		}
	}
	if err = mgr.Add(&meter.Loop{Service: service, Kube: config, Every: *interval, SinkURL: *sink, SinkToken: os.Getenv("COZYAI_SINK_TOKEN")}); err != nil {
		return err
	}
	probeMux := http.NewServeMux()
	probeMux.HandleFunc("GET /healthz", platformhealth.Identity("meter"))
	probeMux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		platformhealth.Identity("meter")(w, r)
	})
	if err = mgr.Add(meter.Server{Addr: *probe, Handler: probeMux}); err != nil {
		return err
	}
	if err = mgr.AddReadyzCheck("postgres", func(r *http.Request) error { return pool.Ping(r.Context()) }); err != nil {
		return err
	}
	return mgr.Start(ctx)
}
