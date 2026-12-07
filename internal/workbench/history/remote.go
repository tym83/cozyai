package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tym83/cozyai/internal/workbench/rag"
)

// Identity verifies signature, issuer, resource audience, expiry, organization
// and group freshness. The existing service.OIDC implements this contract.
type Identity interface {
	Authenticate(context.Context, string) (rag.Principal, error)
}

// RemoteSources is request-scoped: Token is the current caller's access token,
// never an application key or a cached token from another request. Resolve reads
// trusted provider-owned routing on every call and must reject missing/suspended
// knowledge bases. Transport supplies explicit TLS roots/mTLS and bounded I/O.
// Do not construct these fields from request JSON or stored history content.
type RemoteSources struct {
	Auth      Identity
	Token     string
	Resolve   func(context.Context, string) (string, error)
	Transport http.RoundTripper
}

func sameGroups(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

func referenceOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 2048 && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.Contains(raw, "#") &&
		(u.Path == "" || u.Path == "/") && u.RawPath == ""
}

// AuthorizeReferences forwards only the complete reference set. The remote RAG
// service independently authenticates the same bearer and checks current config,
// source content/ACLs across all replicas and durable audit. No decision is cached.
func (s RemoteSources) AuthorizeReferences(ctx context.Context, p rag.Principal, kb string, refs []rag.Reference, now func() time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, rag.MaxRequestDuration)
	defer cancel()
	if now == nil || s.Auth == nil || s.Resolve == nil || s.Transport == nil {
		return ErrUnavailable
	}
	if kb == "" || !validEntry(Entry{Question: "validation", Answer: "validation", KnowledgeBase: kb, References: refs}) ||
		s.Token == "" || len(s.Token) > 32768 || strings.ContainsAny(s.Token, " \t\r\n") {
		return rag.ErrDenied
	}
	if _, err := rag.Filter(p, kb, now()); err != nil {
		return rag.ErrDenied
	}
	verified, err := s.Auth.Authenticate(ctx, s.Token)
	if err != nil || verified.Subject != p.Subject || verified.Tenant != p.Tenant || !sameGroups(verified.Groups, p.Groups) || verified.ValidUntil.Before(p.ValidUntil) {
		return rag.ErrDenied
	}
	origin, err := s.Resolve(ctx, kb)
	if err != nil || !referenceOrigin(origin) {
		return ErrUnavailable
	}
	body, err := json.Marshal(struct {
		References []rag.Reference `json:"references"`
	}{References: refs})
	if err != nil || len(body) > 256<<10 {
		return rag.ErrDenied
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(origin, "/")+"/v1/references/authorize", bytes.NewReader(body))
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("Content-Type", "application/json")
	nonce := uuid.NewString()
	req.Header.Set(rag.ReferenceNonceHeader, nonce)
	client := http.Client{Transport: s.Transport, Timeout: rag.MaxRequestDuration, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer response.Body.Close()
	if err = checkReferenceResponse(response, p, kb, nonce); err != nil {
		return err
	}
	current, err := s.Resolve(ctx, kb)
	if err != nil || current != origin || ctx.Err() != nil {
		return ErrUnavailable
	}
	if _, err = rag.Filter(p, kb, now()); err != nil {
		return rag.ErrDenied
	}
	return nil
}

func checkReferenceResponse(response *http.Response, p rag.Principal, kb, nonce string) error {
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return rag.ErrDenied
	}
	if response.StatusCode != http.StatusNoContent {
		return ErrUnavailable
	}
	digest := sha256.Sum256([]byte(p.Subject))
	for name, want := range map[string]string{rag.ReferenceKnowledgeHeader: kb, rag.ReferenceTenantHeader: p.Tenant, rag.ReferenceSubjectHeader: hex.EncodeToString(digest[:]), rag.ReferenceNonceHeader: nonce, "Cache-Control": "no-store"} {
		values := response.Header.Values(name)
		if len(values) != 1 || values[0] != want {
			return ErrUnavailable
		}
	}
	extra, err := io.ReadAll(io.LimitReader(response.Body, 1))
	if err != nil || len(extra) != 0 {
		return ErrUnavailable
	}
	return nil
}
