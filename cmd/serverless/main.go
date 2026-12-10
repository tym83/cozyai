package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/tym83/cozyai/internal/security"
	"github.com/tym83/cozyai/internal/telemetry"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	platformhealth "github.com/tym83/cozyai/internal/health"
	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/serverless"
	"github.com/tym83/cozyai/internal/store"
)

func main() {
	security.Startup()
	shutdown, telemetryErr := telemetry.Start("serverless")
	if telemetryErr != nil {
		fmt.Fprintln(os.Stderr, telemetryErr)
		os.Exit(1)
	}
	defer shutdown()
	if e := run(); e != nil {
		slog.Error("serverless stopped", "error", e)
		shutdown()
		os.Exit(1)
	}
}

func run() error {
	var listen, internal, health, namespace, kubeconfig string
	flag.StringVar(&listen, "listen", ":8080", "Public API address")
	flag.StringVar(&internal, "internal-listen", ":8090", "Controller API address")
	flag.StringVar(&health, "health-listen", ":8081", "Health and metrics address")
	flag.StringVar(&namespace, "namespace", "cozy-ai", "Controller ServiceAccount namespace")
	flag.StringVar(&kubeconfig, "kubeconfig", "", "Management kubeconfig (default in-cluster)")
	flag.Parse()
	pepperDir := os.Getenv("COZYAI_PEPPER_DIR")
	if pepperDir == "" {
		pepperDir = "/etc/cozyai/pepper"
	}
	ring, err := keymaterial.LoadKeyring(pepperDir)
	if err != nil {
		return err
	}
	workerSecret := []byte(os.Getenv("COZYAI_WORKER_HMAC_SECRET"))
	webhookSecret := []byte(os.Getenv("COZYAI_WEBHOOK_SECRET"))
	if len(workerSecret) < 32 || len(webhookSecret) < 32 {
		return fmt.Errorf("worker and webhook secrets must each be at least 32 bytes")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	pool, e := pgxpool.New(ctx, os.Getenv("COZYAI_PG_DSN"))
	if e != nil {
		return e
	}
	defer pool.Close()
	if _, e = store.Migrate(ctx, pool, 0); e != nil {
		if !errors.Is(e, store.ErrDatabaseAhead) {
			return e
		}
		slog.Warn("database schema ahead", "error", e)
	}
	s := serverless.New(store.NewPGJobs(pool), serverless.PGAuthenticator{Pool: pool, Ring: ring})
	for _, cidr := range strings.Split(os.Getenv("COZYAI_TRUSTED_PROXY_CIDRS"), ",") {
		if strings.TrimSpace(cidr) == "" {
			continue
		}
		p, err := netip.ParsePrefix(strings.TrimSpace(cidr))
		if err != nil {
			return err
		}
		s.TrustedProxies = append(s.TrustedProxies, p)
	}

	corporate, tlsConfig, err := identity.Load(ctx, os.Getenv("COZYAI_IDENTITY_FILE"))
	if err != nil {
		return err
	}
	s.Corporate = corporate
	s.WorkerSecret = workerSecret
	s.WebhookSecret = webhookSecret
	cfg, e := rest.InClusterConfig()
	if kubeconfig != "" {
		cfg, e = clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	if e == nil {
		cfg, e = security.HardenKubernetesConfig(cfg)
	}
	if e != nil {
		return fmt.Errorf("management cluster config: %w", e)
	}
	cfg.ContentType = "application/json"
	cfg.AcceptContentTypes = "application/json"
	kube, e := kubernetes.NewForConfig(cfg)
	if e != nil {
		return e
	}
	s.InternalAuth = serverless.ControllerAuth(kube, namespace)
	if endpoint := os.Getenv("COZYAI_S3_ENDPOINT"); endpoint != "" {
		b := &serverless.S3{Endpoint: endpoint, Bucket: os.Getenv("COZYAI_S3_BUCKET"), Region: os.Getenv("COZYAI_S3_REGION"), AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"), SessionToken: os.Getenv("AWS_SESSION_TOKEN")}
		if b.Bucket == "" || b.Region == "" || b.AccessKey == "" || b.SecretKey == "" {
			return fmt.Errorf("S3 bucket, region and credentials are required")
		}
		s.Blobs = b
	}
	hm := http.NewServeMux()
	hm.HandleFunc("GET /healthz", platformhealth.Identity("serverless"))
	hm.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if e := pool.Ping(c); e != nil {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
	})
	hm.Handle("GET /metrics", promhttp.Handler())
	publicHandler := telemetry.HTTP("serverless.public", s.Public())
	servers := []*http.Server{{Addr: listen, Handler: publicHandler, ReadHeaderTimeout: 5 * time.Second}, {Addr: internal, Handler: telemetry.HTTP("serverless.worker", s.Internal()), ReadHeaderTimeout: 5 * time.Second}, {Addr: health, Handler: hm, ReadHeaderTimeout: 5 * time.Second}}
	if tlsConfig != nil {
		servers = append(servers, &http.Server{Addr: ":8443", Handler: publicHandler, TLSConfig: tlsConfig, ReadHeaderTimeout: 5 * time.Second})
	}

	errs := make(chan error, len(servers))
	for _, srv := range servers {
		srv.ReadHeaderTimeout = 5 * time.Second
		srv.ReadTimeout = 30 * time.Second
		srv.WriteTimeout = 10 * time.Minute
		srv.IdleTimeout = time.Minute
		go func() {
			if srv.TLSConfig != nil {
				errs <- srv.ListenAndServeTLS("", "")
			} else {
				errs <- srv.ListenAndServe()
			}
		}()
	}
	done := make(chan struct{})
	go func() { defer close(done); s.Maintain(ctx) }()
	select {
	case <-ctx.Done():
	case e = <-errs:
		cancel()
	}
	stop, c := context.WithTimeout(context.Background(), 15*time.Second)
	defer c()
	for _, srv := range servers {
		_ = srv.Shutdown(stop)
	}
	<-done
	if errors.Is(e, http.ErrServerClosed) {
		return nil
	}
	return e
}
