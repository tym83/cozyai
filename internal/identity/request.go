package identity

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/security"
	"github.com/tym83/cozyai/internal/store"
)

var tenantName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Config is projected from a Kubernetes ConfigMap. Credentials are mounted Secrets.
type Config struct {
	Issuers      []OIDCConfig            `json:"issuers"`
	SPIFFE       map[string][]Membership `json:"spiffe"`
	TLSCertFile  string                  `json:"tlsCertFile"`
	TLSKeyFile   string                  `json:"tlsKeyFile"`
	ClientCAFile string                  `json:"clientCAFile"`
}

type Requests struct {
	Tokens Authenticator
	SPIFFE map[string][]Membership
}

func Load(ctx context.Context, path string) (*Requests, *tls.Config, error) {
	if path == "" {
		return nil, nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var c Config
	if err = json.Unmarshal(b, &c); err != nil {
		return nil, nil, err
	}
	return c.Build(ctx)
}

func (c Config) Build(ctx context.Context) (*Requests, *tls.Config, error) {
	var chain Chain
	seen := map[string]bool{}
	for _, cfg := range c.Issuers {
		u, err := url.Parse(cfg.IssuerURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || seen[cfg.IssuerURL] {
			return nil, nil, errors.New("unique HTTPS issuer required")
		}
		seen[cfg.IssuerURL] = true
		if len(cfg.GroupMappings) == 0 || (len(cfg.RequiredACR) == 0 && len(cfg.RequiredAMR) == 0) {
			return nil, nil, errors.New("corporate issuer requires explicit group mappings and MFA ACR policy")
		}
		for _, ms := range cfg.GroupMappings {
			if err := validateMemberships(ms); err != nil {
				return nil, nil, err
			}
		}
		if cfg.MaxTokenLifetimeSeconds == 0 {
			cfg.MaxTokenLifetimeSeconds = 7200
		}
		if cfg.MaxTokenLifetimeSeconds < 1 || cfg.MaxTokenLifetimeSeconds > 86400 {
			return nil, nil, errors.New("invalid token lifetime policy")
		}
		if cfg.MaxTokenAgeSeconds == 0 {
			cfg.MaxTokenAgeSeconds = 300
		}
		if cfg.MaxTokenAgeSeconds < 1 || cfg.MaxTokenAgeSeconds > 300 {
			return nil, nil, errors.New("corporate token age must be 1..300 seconds")
		}
		a, err := NewOIDC(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		chain = append(chain, a)
	}
	for id, ms := range c.SPIFFE {
		u, err := url.Parse(id)
		if err != nil || u.Scheme != "spiffe" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" || u.Path == "" {
			return nil, nil, errors.New("invalid SPIFFE binding")
		}
		if err := validateMemberships(ms); err != nil {
			return nil, nil, err
		}
	}
	var tc *tls.Config
	if c.TLSCertFile != "" || c.TLSKeyFile != "" || c.ClientCAFile != "" || len(c.SPIFFE) > 0 {
		cert, err := tls.LoadX509KeyPair(c.TLSCertFile, c.TLSKeyFile)
		if err != nil {
			return nil, nil, err
		}
		ca, err := os.ReadFile(c.ClientCAFile)
		if err != nil {
			return nil, nil, err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(ca) {
			return nil, nil, errors.New("empty client trust bundle")
		}
		tc = security.TLSConfig()
		tc.Certificates, tc.ClientCAs, tc.ClientAuth = []tls.Certificate{cert}, roots, tls.VerifyClientCertIfGiven
	}
	return &Requests{Tokens: chain, SPIFFE: c.SPIFFE}, tc, nil
}

func validateMemberships(ms []Membership) error {
	if len(ms) == 0 {
		return errors.New("empty membership binding")
	}
	for _, m := range ms {
		if !tenantName.MatchString(m.Tenant) {
			return errors.New("invalid tenant namespace")
		}
		switch m.Role {
		case RoleAdmin, RoleSuperAdmin, RoleUse, RoleView, RoleDeveloper, RoleViewer, RoleBilling:
		default:
			return errors.New("invalid platform role")
		}
	}
	return nil
}

// Authenticate never trusts forwarded certificate headers. Only a directly verified
// TLS connection can authenticate a workload. A supplied bearer token takes precedence.
func (a *Requests) Authenticate(r *http.Request) (User, error) {
	if a == nil {
		return User{}, ErrNotRecognised
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		token, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || token == "" || a.Tokens == nil {
			return User{}, ErrNotRecognised
		}
		return a.Tokens.Authenticate(r.Context(), token)
	}
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return User{}, ErrNotRecognised
	}
	leaf := r.TLS.VerifiedChains[0][0]
	now := time.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) || len(leaf.URIs) != 1 {
		return User{}, errors.New("invalid workload certificate")
	}
	id := leaf.URIs[0].String()
	ms, ok := a.SPIFFE[id]
	if !ok {
		return User{}, ErrNotRecognised
	}
	return User{Issuer: "spiffe", Subject: id, Username: id, Memberships: ms}, nil
}

// Key projects an authenticated identity into the existing limits and accounting
// path. Issuer namespaces subjects so independent IdPs cannot share quota buckets.
func Key(u User, requested string) (store.APIKey, error) {
	tenant, err := u.TenantFor(requested, RoleUse, RoleDeveloper, RoleAdmin, RoleSuperAdmin)
	if err != nil {
		return store.APIKey{}, err
	}
	id := fmt.Sprintf("identity-%x", sha256.Sum256([]byte(tenant+"\x00"+u.Issuer+"\x00"+u.Subject)))
	kind := "user"
	if u.Issuer == "spiffe" {
		kind = "service"
	}
	return store.APIKey{ID: id, Tenant: tenant, Owner: u.Subject, OwnerKind: kind}, nil
}
