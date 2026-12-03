// Command workbench-api serves authenticated knowledge retrieval in an
// organization application cluster. Configuration comes from a projected CRD.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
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

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/tym83/cozyai/internal/workbench/rag"
	"github.com/tym83/cozyai/internal/workbench/service"
)

func main() {
	if err := run(); err != nil {
		slog.Error("workbench stopped", "error", err)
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
	flag.Parse()
	if *tenant == "" || *group == "" || *audience == "" || *collection == "" {
		return errors.New("tenant, group, audience and collection are required")
	}
	for _, u := range []string{*issuer, *gateway, *qdrant} {
		if !strings.HasPrefix(u, "https://") {
			return errors.New("all upstreams require HTTPS")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	discovery, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	provider, err := oidc.NewProvider(discovery, *issuer)
	if err != nil {
		return fmt.Errorf("OIDC discovery: %w", err)
	}
	secret := os.Getenv("QDRANT_API_KEY")
	if secret == "" {
		return errors.New("QDRANT_API_KEY is required")
	}
	s := &service.Server{Tenant: *tenant, Auth: service.OIDC{Verifier: provider.Verifier(&oidc.Config{ClientID: *audience}), Tenant: *tenant, RequiredGroup: *group},
		Gateway: rag.JSONClient{BaseURL: *gateway}, Index: rag.Qdrant{Client: rag.JSONClient{BaseURL: *qdrant, APIKey: secret}, Collection: *collection}, Logger: slog.Default(),
		Knowledge: func() (service.Knowledge, error) {
			var k service.Knowledge
			b, err := os.ReadFile(*config)
			if err != nil {
				return k, err
			}
			if len(b) > 1<<20 {
				return k, errors.New("configuration too large")
			}
			err = json.Unmarshal(b, &k)
			return k, err
		},
	}
	server := &http.Server{Addr: ":8443", Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServeTLS(*cert, *key) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}
