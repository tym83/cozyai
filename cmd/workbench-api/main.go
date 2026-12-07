// Command workbench-api serves authenticated knowledge retrieval in an
// organization application cluster. Configuration comes from a projected CRD.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/sys/unix"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/rag"
	"github.com/tym83/cozyai/internal/workbench/service"
)

func main() {
	if err := run(); err != nil {
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("workbench stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	tenant := flag.String("tenant", "", "Organization tier namespace")
	group := flag.String("group", "", "Required fully qualified Keycloak organization group")
	issuer := flag.String("oidc-issuer", "", "Keycloak HTTPS issuer")
	audience := flag.String("oidc-audience", "", "Audience shared with the model gateway")
	gateway := flag.String("gateway", "", "Public HTTPS gateway URL including /v1")
	qdrant := flag.String("qdrant", "", "Organization Qdrant HTTPS endpoint")
	collection := flag.String("collection", "", "Knowledge collection")
	config := flag.String("config", "/etc/workbench/knowledge.json", "Projected knowledge configuration")
	cert := flag.String("tls-cert", "/etc/workbench/tls/tls.crt", "Serving certificate")
	key := flag.String("tls-key", "/etc/workbench/tls/tls.key", "Serving key")
	clientCert := flag.String("client-cert", "/etc/workbench/mtls/tls.crt", "Workload mTLS client certificate for gateway and Qdrant")
	clientKey := flag.String("client-key", "/etc/workbench/mtls/tls.key", "Workload mTLS client key")
	clientCA := flag.String("client-ca", "/etc/workbench/mtls/ca.crt", "CA authenticating incoming ingress/service certificates")
	probe := flag.Bool("probe-ready", false, "Probe this pod's mTLS readiness endpoint")
	probeName := flag.String("probe-server-name", "", "TLS service identity for the local readiness probe")
	auditURL := flag.String("audit-url", "", "Public HTTPS AEP audit-forwarder endpoint")
	auditDir := flag.String("audit-dir", "/var/lib/workbench/audit", "Durable per-replica audit spool")
	auditTokenFile := flag.String("audit-token-file", "/etc/workbench/audit/token", "Organization audit bearer token file")
	replay := flag.Bool("audit-replay", false, "Drain a retained audit spool without serving requests")
	flag.Parse()
	if *probe {
		return probeReady(*probeName, *clientCert, *clientKey)
	}
	if *replay {
		return replayAndReport(*auditDir, *auditURL, *auditTokenFile)
	}
	if *tenant == "" || *group == "" || *audience == "" || *collection == "" {
		return errors.New("tenant, group, audience and collection are required")
	}
	for _, u := range []string{*issuer, *gateway, *qdrant} {
		if !strings.HasPrefix(u, "https://") {
			return errors.New("all upstreams require HTTPS")
		}
	}
	auditClient, err := newAudit(*auditDir, *auditURL, *auditTokenFile)
	if err != nil {
		return err
	}
	defer auditClient.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	auditDone := make(chan struct{})
	go func() { defer close(auditDone); _ = auditClient.Run(ctx) }()
	defer func() { stop(); <-auditDone }()
	certificate, err := tls.LoadX509KeyPair(*clientCert, *clientKey)
	if err != nil {
		return errors.New("workload mTLS credentials unavailable")
	}
	ca, err := os.ReadFile(*clientCA)
	if err != nil {
		return errors.New("incoming mTLS CA unavailable")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("incoming mTLS CA is invalid")
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return errors.New("default HTTP transport unavailable")
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}
	// JWKS refresh outlives initial discovery; timeout individual HTTP calls,
	// not the persistent RemoteKeySet context.
	discovery := oidc.ClientContext(ctx, &http.Client{Transport: transport, Timeout: 15 * time.Second})
	provider, err := oidc.NewProvider(discovery, *issuer)
	if err != nil {
		return fmt.Errorf("OIDC discovery: %w", err)
	}
	secret := os.Getenv("QDRANT_API_KEY")
	if secret == "" {
		return errors.New("QDRANT_API_KEY is required")
	}
	s := &service.Server{
		Audit: auditClient, Tenant: *tenant, Auth: service.OIDC{Verifier: provider.Verifier(&oidc.Config{ClientID: *audience}), Tenant: *tenant, RequiredGroup: *group},
		Gateway: rag.JSONClient{BaseURL: *gateway, Transport: transport}, Index: rag.Qdrant{Client: rag.JSONClient{BaseURL: *qdrant, APIKey: secret, Transport: transport}, Collection: *collection}, Logger: slog.Default(),
		Knowledge: func() (service.Knowledge, error) { return loadKnowledge(*config) },
	}
	server := &http.Server{Addr: ":8443", Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServeTLS(*cert, *key) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 40*time.Second)
		defer cancel()
		if operationErr := server.Shutdown(shutdown); operationErr != nil {
			return fmt.Errorf("workbench-api: shutdown: %w", operationErr)
		}
		return nil
	}
}

func probeReady(serverName, certPath, keyPath string) error {
	if serverName == "" {
		return errors.New("probe TLS server name required")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return errors.New("probe credentials unavailable")
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return errors.New("default HTTP transport unavailable")
	}
	transport := base.Clone()
	defer transport.CloseIdleConnections()
	// Local probes must never send mTLS credentials through an external proxy.
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName, Certificates: []tls.Certificate{cert}}
	client := &http.Client{Transport: transport, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://127.0.0.1:8443/readyz", nil)
	if err != nil {
		return errors.New("invalid readiness probe")
	}
	response, err := client.Do(request)
	if err != nil {
		return errors.New("readiness probe failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("knowledge runtime is not ready")
	}
	return nil
}

func newAudit(dir, endpoint, tokenFile string) (*auditRuntime, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("audit requires a public HTTPS endpoint without URL credentials, query or fragment")
	}
	token, err := os.ReadFile(tokenFile)
	if err != nil || len(token) == 0 || len(token) > 8192 || strings.ContainsAny(strings.TrimSpace(string(token)), "\r\n") {
		return nil, errors.New("audit token unavailable or invalid")
	}
	c, err := audit.New(dir, endpoint, strings.TrimSpace(string(token)))
	if err != nil {
		return nil, errors.New("audit spool unavailable")
	}
	// The stable ordinal and recovery command share this process lock. RWO
	// alone does not prevent two writers on the same node.
	fd, err := unix.Open(filepath.Join(dir, ".writer.lock"), unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, errors.New("audit writer lock unavailable")
	}
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		return nil, errors.New("audit spool already has a writer")
	}
	return &auditRuntime{Client: c, fd: fd}, nil
}

type auditRuntime struct {
	*audit.Client
	fd int
}

func (a *auditRuntime) Close() { _ = unix.Close(a.fd) }

func replayAudit(ctx context.Context, dir, endpoint, tokenFile string) error {
	// A typo must not create an empty directory and report recovery success.
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("retained audit directory unavailable")
	}
	c, err := newAudit(dir, endpoint, tokenFile)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err = c.Flush(ctx); err != nil {
		return errors.New("audit replay incomplete; retained records require retry")
	}
	return nil
}

func loadKnowledge(path string) (service.Knowledge, error) {
	var k service.Knowledge
	b, err := os.ReadFile(path)
	if err != nil {
		return k, fmt.Errorf("read knowledge projection: %w", err)
	}
	if len(b) > 1<<20 {
		return k, errors.New("knowledge projection too large")
	}
	if err = json.Unmarshal(b, &k); err != nil {
		return k, fmt.Errorf("decode knowledge projection: %w", err)
	}
	return k, nil
}

func replayAndReport(dir, endpoint, tokenFile string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := replayAudit(ctx, dir, endpoint, tokenFile); err != nil {
		return err
	}
	if operationErr := json.NewEncoder(os.Stdout).Encode(map[string]bool{"drained": true}); operationErr != nil {
		return fmt.Errorf("workbench-api: encode: %w", operationErr)
	}
	return nil
}
