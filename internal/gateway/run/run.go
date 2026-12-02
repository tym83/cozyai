// Package run assembles the gateway's production adapters and lifecycle.
package run

import (
	"context"
	"encoding/json"
	"errors"
	platformhealth "github.com/tym83/cozyai/internal/health"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway"
	"github.com/tym83/cozyai/internal/gateway/guardrails"
	"github.com/tym83/cozyai/internal/gateway/journal"
	"github.com/tym83/cozyai/internal/gateway/keys"
	"github.com/tym83/cozyai/internal/gateway/limits"
	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/pam"
	"github.com/tym83/cozyai/internal/store"
	coordination "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Config struct {
	PAM                   *pam.Config `json:"pam,omitempty"`
	IdentityFile          string      `json:"identityFile"`
	TrustedProxyCIDRs     []string    `json:"trustedProxyCIDRs"`
	Namespace             string      `json:"namespace"`
	ProviderTenant        string      `json:"providerTenant"`
	Replicas              int         `json:"replicas"`
	RPM, TPM, Concurrency int64
	TenantRPM, TenantTPM  int64
	External              []routing.External `json:"external"`
	Regions               []string           `json:"regions"`
	OIDCIssuer            string             `json:"oidcIssuer"`
	OIDCAudience          string             `json:"oidcAudience"`
	UsernamePrefix        string             `json:"usernamePrefix"`
	GroupsPrefix          string             `json:"groupsPrefix"`
	GuardrailsURL         string             `json:"guardrailsURL"`
	GuardrailsFailOpen    bool               `json:"guardrailsFailOpen"`
	S3Endpoint            string             `json:"s3Endpoint"`
	S3Bucket              string             `json:"s3Bucket"`
	BatchQueue            string             `json:"batchQueue"`
	BodyLimits            map[string]int64   `json:"bodyLimits"`
	MaxKeyHours           int                `json:"maxKeyHours"`
	StreamSeconds         int                `json:"streamSeconds"`
	ShutdownSeconds       int                `json:"shutdownSeconds"`
}
type Options struct{ ConfigFile, PepperDir, DatabaseFile, ValkeyFile, SpoolDir, PublicAddress, HealthAddress string }

func Run(ctx context.Context, o Options) error {
	data, err := os.ReadFile(o.ConfigFile)
	if err != nil {
		return err
	}
	var cfg Config
	if err = json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	if cfg.Namespace == "" {
		cfg.Namespace = "cozy-ai"
	}
	if cfg.ProviderTenant == "" {
		cfg.ProviderTenant = "tenant-aiprov"
	}
	if cfg.Replicas < 2 {
		cfg.Replicas = 2
	}
	if cfg.StreamSeconds <= 0 {
		cfg.StreamSeconds = 600
	}
	if cfg.ShutdownSeconds < cfg.StreamSeconds {
		cfg.ShutdownSeconds = cfg.StreamSeconds + 15
	}
	ring, err := keys.LoadKeyring(o.PepperDir)
	if err != nil {
		return err
	}
	dsn, err := os.ReadFile(o.DatabaseFile)
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, strings.TrimSpace(string(dsn)))
	if err != nil {
		return err
	}
	defer pool.Close()
	if _, err = store.Migrate(ctx, pool, 0); err != nil && !errors.Is(err, store.ErrDatabaseAhead) {
		return err
	}
	rcfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	_ = core.AddToScheme(scheme)
	_ = coordination.AddToScheme(scheme)
	kube, err := kubernetes.NewForConfig(rcfg)
	if err != nil {
		return err
	}
	cached, err := cache.New(rcfg, cache.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	for _, obj := range []client.Object{&ai.InferenceEndpoint{}, &ai.UsagePolicy{}, &ai.RateCard{}} {
		if _, err = cached.GetInformer(ctx, obj); err != nil {
			return err
		}
	}
	runCtx, stop := context.WithCancel(context.Background())
	defer stop()
	errs := make(chan error, 4)
	go func() {
		if e := cached.Start(runCtx); e != nil {
			errs <- e
		}
	}()
	if !cached.WaitForCacheSync(ctx) {
		return errors.New("Kubernetes cache failed to sync")
	}
	cl, err := client.New(rcfg, client.Options{Scheme: scheme, Cache: &client.CacheOptions{Reader: cached, DisableFor: []client.Object{&coordination.Lease{}}}})
	if err != nil {
		return err
	}
	keyStore := store.NewPGAPIKeys(pool)
	kc := keys.NewCache(keyStore, ring, keys.CacheOptions{})
	if err = kc.FullSync(ctx); err != nil {
		return err
	}
	go kc.Run(runCtx)
	valkey, err := os.ReadFile(o.ValkeyFile)
	if err != nil {
		return err
	}
	ro, err := redis.ParseURL(strings.TrimSpace(string(valkey)))
	if err != nil {
		return err
	}
	ro.MaxRetries = 0
	ro.ReadTimeout = time.Second
	ro.WriteTimeout = time.Second
	rd := redis.NewClient(ro)
	defer rd.Close()
	replica := os.Getenv("POD_NAME")
	if replica == "" {
		replica = "gateway-" + uuid.NewString()
	}
	lm := &limits.Manager{Redis: rd, Replica: replica, Replicas: cfg.Replicas}
	go lm.Heartbeat(runCtx)
	var oidcAuth identity.Authenticator
	if cfg.OIDCIssuer != "" {
		if cfg.OIDCAudience == "" {
			return errors.New("OIDC audience is required")
		}
		oidcAuth, err = identity.NewOIDC(ctx, identity.OIDCConfig{IssuerURL: cfg.OIDCIssuer, ClientID: cfg.OIDCAudience, UsernamePrefix: cfg.UsernamePrefix, GroupsPrefix: cfg.GroupsPrefix})
		if err != nil {
			return err
		}
	}
	adminAuth := identity.Chain{oidcAuth, &identity.TokenReviewer{Client: kube, Audiences: []string{"cozyai"}}}
	reg := prometheus.NewRegistry()
	metrics := gateway.NewMetrics(reg)
	router := &routing.Router{Client: cl, ProviderTenant: cfg.ProviderTenant, Externals: cfg.External, AllowedRegions: cfg.Regions}
	act := &routing.Activator{Client: cl, Activity: lm, Namespace: cfg.Namespace, Replica: replica, OnQueue: func(n int) { metrics.Queue.Add(float64(n)) }, OnWait: func(d time.Duration) { metrics.Activation.Observe(d.Seconds()) }}
	usageStore := store.NewPGUsageEvents(pool)
	j, err := journal.Open(filepath.Join(o.SpoolDir, replica, "usage.jsonl"), 4<<30, usageStore)
	if err != nil {
		return err
	}
	defer j.Close()
	go j.Run(runCtx, func(e error) { slog.Error("usage flush failed", "error", e) })
	go func() {
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for {
			if err := journal.Replay(runCtx, o.SpoolDir, usageStore); err != nil {
				slog.Error("orphan journal replay failed", "error", err)
			}
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
			}
		}
	}()

	s := &gateway.Server{Keys: kc, Identity: oidcAuth, Router: router, Activator: act, Limits: lm, Policy: &gateway.Policy{Client: cl, History: usageStore, DefaultRPM: cfg.RPM, DefaultTPM: cfg.TPM, DefaultConcurrency: cfg.Concurrency, TenantRPM: cfg.TenantRPM, TenantTPM: cfg.TenantTPM}, Journal: j, Replica: replica, Metrics: metrics, BodyLimits: cfg.BodyLimits, MaxDuration: time.Duration(cfg.StreamSeconds) * time.Second, Audit: &gateway.Audit{Writer: os.Stdout, Stream: replica + "/" + uuid.NewString()}}
	for _, cidr := range cfg.TrustedProxyCIDRs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil {
			return err
		}
		s.TrustedProxies = append(s.TrustedProxies, p)
	}
	corporate, tlsConfig, err := identity.Load(ctx, cfg.IdentityFile)
	if err != nil {
		return err
	}
	s.Corporate = corporate
	if corporate != nil {
		if oidcAuth != nil {
			return errors.New("legacy OIDC and corporate identity cannot be enabled together")
		}
		adminAuth = identity.Chain{corporate.Tokens, &identity.TokenReviewer{Client: kube, Audiences: []string{"cozyai"}}}
	}
	if cfg.PAM != nil {
		if corporate == nil || tlsConfig == nil {
			return errors.New("PAM requires corporate identity and direct mTLS")
		}
		s.BreakGlass, err = pam.New(*cfg.PAM, corporate.Tokens, kube)
		if err != nil {
			return err
		}
	}
	s.Admin = &gateway.Admin{Audit: s.Audit, Store: keyStore, Cache: kc, Auth: adminAuth, Authorizer: &identity.SARAuthorizer{Client: kube}, MaxTTL: time.Duration(cfg.MaxKeyHours) * time.Hour}
	if cfg.GuardrailsURL != "" {
		s.Guard = &guardrails.HTTP{URL: cfg.GuardrailsURL, FailOpen: cfg.GuardrailsFailOpen}
	}
	bs := store.NewPGBatches(pool)
	batch := &gateway.BatchAPI{Files: bs, Batches: bs, Jobs: &store.PGBatchQueue{Pool: pool}, Router: router, QueueID: cfg.BatchQueue, OpenLimit: 1000, MaxBytes: cfg.BodyLimits["/v1/files"]}
	if cfg.S3Endpoint != "" {
		s3, err := minio.New(cfg.S3Endpoint, &minio.Options{Creds: credentials.NewEnvAWS(), Secure: true})
		if err != nil {
			return err
		}
		batch.Objects = &gateway.S3{Client: s3, Bucket: cfg.S3Bucket}
	}
	s.Batch = batch
	if cfg.BatchQueue != "" {
		go func() {
			for runCtx.Err() == nil {
				lock := &resourcelock.LeaseLock{LeaseMeta: metav1.ObjectMeta{Name: "cozyai-gateway-batches", Namespace: cfg.Namespace}, Client: kube.CoordinationV1(), LockConfig: resourcelock.ResourceLockConfig{Identity: replica}}
				leaderelection.RunOrDie(runCtx, leaderelection.LeaderElectionConfig{Lock: lock, LeaseDuration: 30 * time.Second, RenewDeadline: 20 * time.Second, RetryPeriod: 5 * time.Second, ReleaseOnCancel: true, Callbacks: leaderelection.LeaderCallbacks{OnStartedLeading: func(leader context.Context) {
					t := time.NewTicker(2 * time.Second)
					defer t.Stop()
					for {
						select {
						case <-leader.Done():
							return
						case <-t.C:
							if e := batch.Sync(leader); e != nil {
								slog.Error("batch reconciliation failed", "error", e)
							}
						}
					}
				}, OnStoppedLeading: func() { slog.Info("batch leadership released") }}})
			}
		}()
	}

	health := http.NewServeMux()
	health.HandleFunc("/healthz", platformhealth.Identity("gateway"))
	health.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.Ready() {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
	})
	health.HandleFunc("/drain", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" && r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		s.Drain()
		w.WriteHeader(200)
	})
	health.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	public := &http.Server{Addr: o.PublicAddress, Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	probe := &http.Server{Addr: o.HealthAddress, Handler: health, ReadHeaderTimeout: 5 * time.Second}
	var secure *http.Server
	if tlsConfig != nil {
		secure = &http.Server{Addr: ":8443", Handler: s, TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
		go func() { errs <- secure.ListenAndServeTLS("", "") }()
	}
	go func() { errs <- public.ListenAndServe() }()
	go func() { errs <- probe.ListenAndServe() }()
	select {
	case <-ctx.Done():
	case err = <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server stopped", "error", err)
		}
	}
	s.Drain()
	shutdown, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.ShutdownSeconds)*time.Second)
	defer cancel()
	if e := public.Shutdown(shutdown); e != nil {
		_ = public.Close()
		err = e
	}
	if secure != nil {
		if e := secure.Shutdown(shutdown); e != nil {
			_ = secure.Close()
			err = e
		}
	}
	_ = probe.Shutdown(shutdown)
	stop()
	if e := j.Flush(shutdown); e != nil {
		slog.Error("final usage flush failed; retained in journal", "error", e)
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
