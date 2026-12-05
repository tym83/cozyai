// Command guardrails serves the authenticated gateway inspection contract.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/guardrails"
	"github.com/tym83/cozyai/internal/security"
	"github.com/tym83/cozyai/internal/telemetry"
)

func main() {
	security.Startup()
	if err := run(); err != nil {
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("guardrails stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", ":8090", "Internal HTTPS listener")
	cert := flag.String("tls-cert", "/etc/guardrails/tls/tls.crt", "TLS certificate")
	key := flag.String("tls-key", "/etc/guardrails/tls/tls.key", "TLS private key")
	caFile := flag.String("client-ca", "/etc/guardrails/tls/ca.crt", "CA for gateway/client mTLS certificates")
	bao := flag.String("transit-url", "", "OpenBao HTTPS URL")
	baoToken := flag.String("transit-token", "/etc/guardrails/credentials/transit-token", "OpenBao token file")
	db := flag.String("database-file", "/etc/guardrails/credentials/database-url", "Database URL file")
	auditURL := flag.String("audit-url", "", "AEP /cozyai HTTPS audit receiver")
	auditToken := flag.String("audit-token", "/etc/guardrails/credentials/audit-token", "Audit token file")
	caller := flag.String("gateway-user", "system:serviceaccount:cozy-ai:cozyai-gateway", "Exact gateway ServiceAccount")
	flag.Parse()
	shutdown, err := telemetry.Start("guardrails")
	if err != nil {
		return fmt.Errorf("start telemetry: %w", err)
	}
	defer shutdown()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	store, err := contentlog.Open(ctx, *db, *bao, *baoToken)
	if err != nil {
		return fmt.Errorf("open content journal: %w", err)
	}
	defer store.Pool.Close()
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("load Kubernetes config: %w", err)
	}
	cfg.QPS, cfg.Burst = guardrails.KubernetesReadQPS, guardrails.KubernetesReadBurst
	cfg, err = security.HardenKubernetesConfig(cfg)
	if err != nil {
		return fmt.Errorf("enforce Kubernetes security: %w", err)
	}
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create policy client: %w", err)
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create TokenReview client: %w", err)
	}
	httpClient := contentlog.HTTPClient()
	svc := &guardrails.Service{Policies: guardrails.KubernetesPolicies{Reader: cl}, Inspector: guardrails.Worker{URL: "http://127.0.0.1:8091/inspect", Client: httpClient}, Recorder: guardrails.ContentRecorder{Client: cl, Store: store}}
	auth := guardrails.Auth{Kubernetes: kube, GatewayUser: *caller}
	mux := http.NewServeMux()
	mux.Handle("/internal/guardrails/v1/check", auth.Protect(svc))
	mux.Handle("GET /internal/guardrails/v1/content/{tenant}/{id}", guardrails.ContentHandler{Auth: auth, Store: store, Grants: guardrails.ChangeRequests{Reader: cl}})
	latency := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "cozyai_guardrails_check_seconds", Help: "Inspection latency including audit and encryption.", Buckets: []float64{.01, .025, .05, .1, .25, .5, 1, 2, 5}})
	registry := prometheus.NewRegistry()
	registry.MustRegister(latency)
	registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "cozyai_guardrails_audit_pending", Help: "Undelivered durable audit events; -1 means database query failed."}, func() float64 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var count int64
		if err := store.Pool.QueryRow(ctx, "SELECT count(*) FROM guardrail_audit_outbox WHERE delivered_at IS NULL").Scan(&count); err != nil {
			return -1
		}
		return float64(count)
	}))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		defer func() { latency.Observe(time.Since(start).Seconds()) }()
		mux.ServeHTTP(w, r)
	})
	ca, err := os.ReadFile(*caFile)
	if err != nil {
		return fmt.Errorf("read client CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("invalid client CA")
	}
	server := &http.Server{Addr: *listen, Handler: telemetry.HTTP("guardrails.request", handler), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}}
	security.ApplyTLSConfig(server.TLSConfig)
	if _, err := tls.LoadX509KeyPair(*cert, *key); err != nil {
		return fmt.Errorf("load TLS certificate: %w", err)
	}
	server.TLSConfig.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		c, e := tls.LoadX509KeyPair(*cert, *key)
		if e != nil {
			return nil, fmt.Errorf("reload TLS certificate: %w", e)
		}
		return &c, nil
	}
	health := http.NewServeMux()
	health.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	health.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	health.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:8091/readyz", nil)
		resp, err := httpClient.Do(req)
		if err != nil {
			http.Error(w, "worker unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || store.Pool.Ping(ctx) != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	probe := &http.Server{Addr: ":8081", Handler: telemetry.HTTP("guardrails.health", health), ReadHeaderTimeout: time.Second}
	if !strings.HasPrefix(*auditURL, "https://") {
		return errors.New("audit-url requires HTTPS")
	}
	go (contentlog.Forwarder{Store: store, URL: *auditURL, TokenFile: *auditToken, Client: httpClient}).Run(ctx)
	errs := make(chan error, 2)
	go func() { errs <- server.ListenAndServeTLS("", "") }()
	go func() { errs <- probe.ListenAndServe() }()
	select {
	case err = <-errs:
		cancel()
	case <-ctx.Done():
	}
	stop, done := context.WithTimeout(context.Background(), 15*time.Second)
	defer done()
	_ = server.Shutdown(stop)
	_ = probe.Shutdown(stop)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve guardrails: %w", err)
	}
	return nil
}
