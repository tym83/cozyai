// Command sandbox-api serves tenant sandbox sessions through workload APIs.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/go-logr/logr"

	"github.com/tym83/cozyai/internal/security"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	platformhealth "github.com/tym83/cozyai/internal/health"
	"github.com/tym83/cozyai/internal/sandboxapi"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/telemetry"
	"github.com/tym83/cozyai/internal/version"
	"github.com/tym83/cozyai/internal/workload"
)

func main() {
	security.Startup()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	var addr, health, meter, keyfile string
	var showVersion bool
	flag.StringVar(&addr, "listen", ":8080", "Public listen address")
	flag.StringVar(&health, "health-listen", ":8081", "Health and metrics address")
	flag.StringVar(&meter, "meter-url", "http://cozyai-meter:8090", "Meter admission URL")
	flag.StringVar(&keyfile, "hmac-keys-file", "/etc/cozyai/keys/hmac-keys.json", "JSON object of HMAC key id to base64 secret")
	flag.BoolVar(&showVersion, "version", false, "Print build version")
	flag.Parse()
	shutdown, telemetryErr := telemetry.Start("sandbox-api")
	if telemetryErr != nil {
		return fmt.Errorf("start telemetry: %w", telemetryErr)
	}
	defer shutdown()
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if showVersion {
		fmt.Println(version.Version)
		return nil
	}
	ctx := ctrl.SetupSignalHandler()
	data, err := os.ReadFile(keyfile)
	if err != nil {
		return err
	}
	keys := map[string][]byte{}
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	if len(keys) == 0 {
		return fmt.Errorf("HMAC keys required")
	}
	for _, v := range keys {
		if len(v) < 32 {
			return fmt.Errorf("HMAC keys must be at least 32 bytes")
		}
	}
	db, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := store.Migrate(ctx, db, 0); err != nil && !errors.Is(err, store.ErrDatabaseAhead) {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err == nil {
		cfg, err = security.HardenKubernetesConfig(cfg)
	}
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := api.AddToScheme(scheme); err != nil {
		return err
	}
	mgmt, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	s := &sandboxapi.Server{Management: mgmt, Resolver: &workload.SecretResolver{Management: mgmt, Scheme: scheme}, Auth: &sandboxapi.KeyAuth{DB: db, HMACKeys: keys}, Admitter: &core.HTTPAdmitter{URL: meter, TokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token"}, Executor: sandboxapi.KubernetesExecutor{}}
	probes := http.NewServeMux()
	probes.HandleFunc("GET /healthz", platformhealth.Identity("sandbox-api"))
	probes.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if db.Ping(ctx) != nil {
			http.Error(w, "database unavailable", 503)
			return
		}
		platformhealth.Identity("sandbox-api")(w, r)
	})
	probes.Handle("GET /metrics", promhttp.Handler())
	servers := []*http.Server{{Addr: addr, Handler: telemetry.HTTP("sandbox-api.http", s.Handler()), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}, {Addr: health, Handler: probes, ReadHeaderTimeout: 5 * time.Second}}
	errs := make(chan error, len(servers))
	for _, srv := range servers {
		go func() { errs <- srv.ListenAndServe() }()
	}
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(stop)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
