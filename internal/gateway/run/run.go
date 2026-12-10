// Package run assembles the gateway's production adapters and lifecycle.
package run

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/telemetry"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	coordination "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/gateway"
	"github.com/tym83/cozyai/internal/gateway/agents"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/guardrails"
	"github.com/tym83/cozyai/internal/gateway/journal"
	"github.com/tym83/cozyai/internal/gateway/keys"
	"github.com/tym83/cozyai/internal/gateway/limits"
	"github.com/tym83/cozyai/internal/gateway/routing"
	platformhealth "github.com/tym83/cozyai/internal/health"
	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/organizationapi"
	"github.com/tym83/cozyai/internal/orgpolicy"
	"github.com/tym83/cozyai/internal/pam"
	"github.com/tym83/cozyai/internal/security"
	"github.com/tym83/cozyai/internal/store"
)

type Config struct {
	OrganizationTenant    string      `json:"organizationTenant"`
	AgentsEnabled         bool        `json:"agentsEnabled"`
	AgentExchangeURL      string      `json:"agentExchangeURL"`
	AgentExchangeClientID string      `json:"agentExchangeClientID"`
	AgentExchangeSecret   string      `json:"agentExchangeSecret"`
	AgentAuditURL         string      `json:"agentAuditURL"`
	AgentAuditSecret      string      `json:"agentAuditSecret"`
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
	GuardrailsTLSDir      string             `json:"guardrailsTLSDir"`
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
	if err == nil {
		rcfg, err = security.HardenKubernetesConfig(rcfg)
	}
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	_ = ai.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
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
	runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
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
	directPolicy, err := client.New(rcfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	organizationPolicy := &orgpolicy.Evaluator{Reader: directPolicy, Tenant: cfg.OrganizationTenant, GuardrailsEnabled: cfg.GuardrailsURL != ""}
	policyDenials := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "cozyai_organization_policy_denials_total", Help: "Organization admission refusals by stable code."}, []string{"code"})
	reg.MustRegister(policyDenials)
	router := &routing.Router{Client: cl, ProviderTenant: cfg.ProviderTenant, Externals: cfg.External, AllowedRegions: cfg.Regions, Admission: func(ctx context.Context, k store.APIKey, name string, target routing.Target) error {
		err := organizationPolicy.Check(ctx, k, name, target)
		if err != nil {
			code := "organization_policy_unavailable"
			if ae, ok := errors.AsType[*apierr.Error](err); ok {
				code = ae.Code
			}
			policyDenials.WithLabelValues(code).Inc()
		}
		if err != nil {
			return fmt.Errorf("organization admission: %w", err)
		}
		return nil
	}}
	act := &routing.Activator{Client: cl, Activity: lm, Namespace: cfg.Namespace, Replica: replica, OnQueue: func(n int) { metrics.Queue.Add(float64(n)) }, OnWait: func(d time.Duration) { metrics.Activation.Observe(d.Seconds()) }}
	usageStore := store.NewPGUsageEvents(pool)
	j, err := journal.Open(filepath.Join(o.SpoolDir, replica, "usage.jsonl"), 4<<30, usageStore)
	if err != nil {
		return err
	}
	defer j.Close()
	// Rebuild durable budget history before serving external requests after restart.
	if cfg.AgentsEnabled {
		if err = j.Flush(ctx); err != nil {
			return fmt.Errorf("external usage recovery: %w", err)
		}
		if err = journal.Replay(ctx, o.SpoolDir, usageStore); err != nil {
			return fmt.Errorf("external orphan usage recovery: %w", err)
		}
	}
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
	agentAuth := oidcAuth
	if corporate != nil {
		if oidcAuth != nil {
			return errors.New("legacy OIDC and corporate identity cannot be enabled together")
		}
		agentAuth = corporate.Tokens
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
	s.OrganizationAdmission = func(ctx context.Context, tenant, path string) error {
		p, err := organizationPolicy.Load(ctx, tenant)
		if err != nil {
			policyDenials.WithLabelValues("organization_policy_unavailable").Inc()
			return fmt.Errorf("load organization policy: %w", err)
		}
		if p != nil && (strings.HasPrefix(path, "/v1/agents/") || strings.HasPrefix(path, "/v1/batches") || strings.HasPrefix(path, "/v1/files")) {
			return apierr.New(403, "organization_route_not_supported", "organization policies require synchronous inference routes")
		}
		return nil
	}
	s.Organizations = &organizationapi.Server{Reader: directPolicy, Auth: oidcAuth, Corporate: corporate, Keys: keyStore, Usage: usageStore, Tenant: cfg.OrganizationTenant}

	s.Admin = &gateway.Admin{Tenant: cfg.OrganizationTenant, ValidateKey: func(ctx context.Context, tenant string, spec ai.APIKeySpec) error {
		return organizationPolicy.ValidateKey(ctx, tenant, spec, router)
	}, Audit: s.Audit, Store: keyStore, Cache: kc, Auth: adminAuth, Authorizer: &identity.SARAuthorizer{Client: kube}, MaxTTL: time.Duration(cfg.MaxKeyHours) * time.Hour}
	if cfg.GuardrailsURL != "" {
		if cfg.GuardrailsFailOpen {
			return errors.New("global guardrailsFailOpen is unsafe; use AIGuardrails tier policy")
		}
		if !strings.HasPrefix(cfg.GuardrailsURL, "https://") {
			return errors.New("guardrails requires HTTPS")
		}
		if cfg.GuardrailsTLSDir == "" {
			return errors.New("guardrailsTLSDir required for mTLS")
		}
		loadCert := func() (tls.Certificate, error) {
			return tls.LoadX509KeyPair(filepath.Join(cfg.GuardrailsTLSDir, "tls.crt"), filepath.Join(cfg.GuardrailsTLSDir, "tls.key"))
		}
		_, err := loadCert()
		if err != nil {
			return err
		}
		ca, err := os.ReadFile(filepath.Join(cfg.GuardrailsTLSDir, "ca.crt"))
		if err != nil {
			return fmt.Errorf("read guardrails CA: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(ca) {
			return errors.New("invalid guardrails CA")
		}
		guardClient := contentlog.HTTPClient()
		guardTLS, err := security.CorporateTLSConfig(roots)
		if err != nil {
			return fmt.Errorf("guardrails TLS policy: %w", err)
		}
		guardTLS.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { c, e := loadCert(); return &c, e }
		guardClient.Transport = &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: guardTLS}
		direct, err := client.New(rcfg, client.Options{Scheme: scheme})
		if err != nil {
			return err
		}
		auditStore := &contentlog.Store{Pool: pool}
		// #nosec G101 -- This is the standard projected token file path, not credential material.
		s.Guard = &guardrails.HTTP{URL: cfg.GuardrailsURL, Client: guardClient, TokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token", Failure: func(ctx context.Context, r guardrails.Request, cause error) (guardrails.Decision, error) {
			ctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			organization, err := organizationPolicy.Load(ctx, r.Tenant)
			if err != nil {
				return guardrails.Decision{}, cause
			}
			if organization != nil {
				if organization.Spec.Guardrails == nil || organization.Spec.Guardrails.FailMode != "open" {
					return guardrails.Decision{}, cause
				}
				// A failed content journal cannot be replaced by metadata-only logging.
				if organization.Spec.ContentLogging != "off" {
					return guardrails.Decision{}, cause
				}
				if err := auditStore.Audit(ctx, "filter.failure.open", "gateway", r.Tenant, r.Model); err != nil {
					return guardrails.Decision{}, fmt.Errorf("persist guardrail audit: %w", err)
				}
				return guardrails.Decision{Action: "allow", StreamMillis: 5000, PolicyUID: string(organization.UID), PolicyGeneration: organization.Generation}, nil
			}
			var list ai.AIGuardrailsList
			if err := direct.List(ctx, &list, client.InNamespace(r.Tenant)); err != nil {
				return guardrails.Decision{}, cause
			}
			var policy *ai.AIGuardrails
			for i := range list.Items {
				p := &list.Items[i]
				if p.Spec.Model == r.Model {
					if policy != nil {
						return guardrails.Decision{}, cause
					}
					policy = p
				}
			}
			if policy == nil || policy.DeletionTimestamp != nil || policy.Spec.Tier != "nonprod" {
				return guardrails.Decision{}, cause
			}
			if err := auditStore.Audit(ctx, "filter.failure.open", "gateway", r.Tenant, r.Model); err != nil {
				return guardrails.Decision{}, fmt.Errorf("guardrails outage audit: %w", err)
			}
			return guardrails.Decision{Action: "allow", StreamMillis: policy.Spec.StreamMillis}, nil
		}}
	}

	if httpGuard, ok := s.Guard.(*guardrails.HTTP); ok {
		raw := *httpGuard
		raw.Failure = nil
		organizationPolicy.RuntimeCheck = func(ctx context.Context, p *ai.AIOrganizationPolicy) error {
			if p.Spec.Guardrails == nil {
				return nil
			}
			d, err := raw.Check(ctx, guardrails.Request{Phase: "policy", Tenant: p.Namespace, Model: "organization-readiness", Body: json.RawMessage(`{}`)})
			if err != nil {
				return fmt.Errorf("probe organization guardrails: %w", err)
			}
			if d.PolicyUID != string(p.UID) || d.PolicyGeneration != p.Generation {
				return errors.New("guardrail service has not loaded organization generation")
			}
			return nil
		}
		s.Guard = orgpolicy.Guard{Evaluator: organizationPolicy, Next: s.Guard}
	}
	policyLogger := slog.Default().With("component", "organization-policy")
	go organizationPolicy.Run(runCtx, directPolicy, func(err error) {
		policyLogger.ErrorContext(runCtx, "organization policy acknowledgement failed", "error", err)
	})

	if cfg.AgentsEnabled {
		if err := agents.ValidateEndpoints(cfg.AgentExchangeURL, cfg.AgentAuditURL, cfg.GuardrailsURL); err != nil {
			return errors.New("agents require HTTPS exchange, audit and guardrails endpoints")
		}
		if cfg.GuardrailsURL == "" || cfg.GuardrailsFailOpen || agentAuth == nil {
			return errors.New("agents require OIDC and fail-closed guardrails")
		}
		direct, err := client.New(rcfg, client.Options{Scheme: scheme})
		if err != nil {
			return err
		}
		var auditSecret corev1.Secret
		if err = direct.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: cfg.AgentAuditSecret}, &auditSecret); err != nil {
			return err
		}
		spool, err := audit.New(filepath.Join(o.SpoolDir, replica, "agent-audit"), cfg.AgentAuditURL, string(auditSecret.Data["token"]))
		if err != nil {
			return err
		}
		s.Agents = &agents.Service{Reader: direct, Guard: &guardrails.HTTP{URL: cfg.GuardrailsURL}, Audit: agents.AEPAudit{Client: spool}, Limits: agents.RedisLimiter{Client: rd}, Identity: agentAuth, MCP: agents.MCPClient{}, Models: agents.HTTPModels{Reader: direct}, Accounting: s.ExternalAccounting(), Exchange: agents.KubernetesExchange{Reader: direct, Namespace: cfg.Namespace, Secret: cfg.AgentExchangeSecret, URL: cfg.AgentExchangeURL, ClientID: cfg.AgentExchangeClientID}}
		go func() {
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					if err := agents.ReplayAudit(runCtx, o.SpoolDir, cfg.AgentAuditURL, string(auditSecret.Data["token"])); err != nil {
						slog.Error("agent audit delivery pending")
					}
				}
			}
		}()
	}
	bs := store.NewPGBatches(pool)
	batch := &gateway.BatchAPI{Files: bs, Batches: bs, Jobs: &store.PGBatchQueue{Pool: pool}, Router: router, QueueID: cfg.BatchQueue, OpenLimit: 1000, MaxBytes: cfg.BodyLimits["/v1/files"]}
	if cfg.S3Endpoint != "" {
		transport, err := security.ObjectStorageTransport()
		if err != nil {
			return fmt.Errorf("configure object storage TLS: %w", err)
		}
		s3, err := minio.New(cfg.S3Endpoint, &minio.Options{Creds: credentials.NewEnvAWS(), Secure: true, Transport: transport})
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
	public := &http.Server{Addr: o.PublicAddress, Handler: telemetry.HTTP("gateway.request", s), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	probe := &http.Server{Addr: o.HealthAddress, Handler: health, ReadHeaderTimeout: 5 * time.Second}
	var secure *http.Server
	if tlsConfig != nil {
		secure = &http.Server{Addr: ":8443", Handler: public.Handler, TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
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
