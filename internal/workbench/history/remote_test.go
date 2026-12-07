package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/rag"
	"github.com/tym83/cozyai/internal/workbench/service"
)

type identityFunc func(context.Context, string) (rag.Principal, error)

func (f identityFunc) Authenticate(c context.Context, s string) (rag.Principal, error) {
	return f(c, s)
}

type auditFunc func(audit.Event) error

func (f auditFunc) Append(e audit.Event) error { return f(e) }
func bindResponse(w http.ResponseWriter, p rag.Principal, kb, nonce string) {
	d := sha256.Sum256([]byte(p.Subject))
	w.Header().Set(rag.ReferenceKnowledgeHeader, kb)
	w.Header().Set(rag.ReferenceTenantHeader, p.Tenant)
	w.Header().Set(rag.ReferenceSubjectHeader, hex.EncodeToString(d[:]))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(rag.ReferenceNonceHeader, nonce)
}

func TestRemoteSourcesThroughActualKnowledgeHandler(t *testing.T) {
	_, _, p, e := fixture()
	now := time.Now()
	texts := []string{"private cited source", "private uncited source"}
	for i := range e.References {
		d := sha256.Sum256([]byte(texts[i]))
		e.References[i].SHA256 = hex.EncodeToString(d[:])
	}
	var revoked atomic.Bool
	var indexCalls, events atomic.Int32
	index := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		indexCalls.Add(1)
		if r.URL.Query().Get("consistency") != "all" || r.Header.Get("Authorization") != "" {
			t.Error("index consistency or credential boundary")
		}
		points := []any{}
		groups := p.Groups
		if revoked.Load() {
			groups = []string{"other"}
		}
		for i, ref := range e.References {
			points = append(points, map[string]any{"id": ref.ID, "payload": map[string]any{"tenant": p.Tenant, "knowledge_base": e.KnowledgeBase, "document": ref.Document, "text": texts[i], "groups": groups, "acl_checked_at": now.UnixMilli()}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": points}})
	}))
	defer index.Close()
	auth := identityFunc(func(_ context.Context, token string) (rag.Principal, error) {
		if token != "user-token" {
			return rag.Principal{}, rag.ErrDenied
		}
		return p, nil
	})
	server := service.Server{
		Tenant: p.Tenant, Auth: auth, Knowledge: func() (service.Knowledge, error) { return service.Knowledge{Name: e.KnowledgeBase}, nil },
		Index: rag.Qdrant{Collection: "research", Client: rag.JSONClient{BaseURL: index.URL, Transport: index.Client().Transport}},
		Audit: auditFunc(func(event audit.Event) error {
			events.Add(1)
			if event.Actor != p.Subject || event.Organization != p.Tenant {
				t.Error("audit identity changed")
			}
			return nil
		}),
	}
	handler := server.Handler()
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/references/authorize" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer user-token" || r.Header.Get("X-User") != "" {
			t.Error("wrong source authorization request")
		}
		handler.ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	remote := RemoteSources{Auth: auth, Token: "user-token", Transport: endpoint.Client().Transport, Resolve: func(context.Context, string) (string, error) { return endpoint.URL, nil }}
	if err := remote.AuthorizeReferences(t.Context(), p, e.KnowledgeBase, e.References, time.Now); err != nil {
		t.Fatal(err)
	}
	if indexCalls.Load() != 2 || events.Load() != 2 {
		t.Fatal("missing repeated source checks/audit")
	}
	revoked.Store(true)
	if err := remote.AuthorizeReferences(t.Context(), p, e.KnowledgeBase, e.References, time.Now); !errors.Is(err, rag.ErrDenied) {
		t.Fatal("cached authorization survived source revocation", err)
	}
	if indexCalls.Load() != 3 {
		t.Fatal("revocation was not observed at source")
	}
}

func TestRemoteSourcesRejectsUnboundOrFailedDecisions(t *testing.T) {
	for _, scenario := range []string{"missing-tenant", "wrong-tenant", "wrong-knowledge", "wrong-subject", "duplicate", "cache", "unauthorized", "forbidden", "json-success", "unavailable", "redirect", "changed-route", "expired", "wrong-ca", "missing-nonce", "wrong-nonce"} {
		t.Run(scenario, func(t *testing.T) {
			_, _, p, e := fixture()
			var now atomic.Int64
			now.Store(time.Now().UnixNano())
			clock := func() time.Time { return time.Unix(0, now.Load()) }
			var leaked atomic.Int32
			destination := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Add(1) }))
			defer destination.Close()
			endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bindResponse(w, p, e.KnowledgeBase, r.Header.Get(rag.ReferenceNonceHeader))
				status := 204
				switch scenario {
				case "missing-tenant":
					w.Header().Del(rag.ReferenceTenantHeader)
				case "wrong-tenant":
					w.Header().Set(rag.ReferenceTenantHeader, "tenant-other")
				case "wrong-knowledge":
					w.Header().Set(rag.ReferenceKnowledgeHeader, "other")
				case "wrong-subject":
					w.Header().Set(rag.ReferenceSubjectHeader, strings.Repeat("0", 64))
				case "duplicate":
					w.Header().Add(rag.ReferenceKnowledgeHeader, e.KnowledgeBase)
				case "cache":
					w.Header().Del("Cache-Control")
				case "missing-nonce":
					w.Header().Del(rag.ReferenceNonceHeader)
				case "wrong-nonce":
					w.Header().Set(rag.ReferenceNonceHeader, "stale")
				case "unauthorized":
					status = 401
				case "forbidden":
					status = 403
				case "json-success":
					status = 200
				case "unavailable":
					status = 503
				case "redirect":
					status = 307
					w.Header().Set("Location", destination.URL)
				case "expired":
					now.Store(p.ValidUntil.Add(time.Minute).UnixNano())
				}
				w.WriteHeader(status)
			}))
			defer endpoint.Close()
			resolves := 0
			remote := RemoteSources{
				Auth: identityFunc(func(context.Context, string) (rag.Principal, error) { return p, nil }), Token: "private-token-fixture", Transport: endpoint.Client().Transport,
				Resolve: func(context.Context, string) (string, error) {
					resolves++
					if scenario == "changed-route" && resolves > 1 {
						return destination.URL, nil
					}
					return endpoint.URL, nil
				},
			}
			if scenario == "wrong-ca" {
				remote.Transport = &http.Transport{}
			}
			err := remote.AuthorizeReferences(t.Context(), p, e.KnowledgeBase, e.References, clock)
			want := ErrUnavailable
			if scenario == "unauthorized" || scenario == "forbidden" || scenario == "expired" {
				want = rag.ErrDenied
			}
			if !errors.Is(err, want) || leaked.Load() != 0 {
				t.Fatal("unbound result or credential redirect accepted", err)
			}
			if strings.Contains(err.Error(), remote.Token) {
				t.Fatal("token in error")
			}
		})
	}
}

func TestRemoteSourcesBindsVerifiedTokenBeforeNetwork(t *testing.T) {
	for _, field := range []string{"subject", "tenant", "groups", "expiry", "verification", "empty-token", "injected-token", "oversized-token"} {
		t.Run(field, func(t *testing.T) {
			_, _, p, e := fixture()
			verified := p
			verified.Groups = append([]string(nil), p.Groups...)
			var calls atomic.Int32
			endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				bindResponse(w, p, e.KnowledgeBase, r.Header.Get(rag.ReferenceNonceHeader))
				w.WriteHeader(http.StatusNoContent)
			}))
			defer endpoint.Close()
			remote := RemoteSources{Token: "user-token", Transport: endpoint.Client().Transport, Resolve: func(context.Context, string) (string, error) { return endpoint.URL, nil }}
			switch field {
			case "subject":
				verified.Subject = "bob"
			case "tenant":
				verified.Tenant = "other"
			case "groups":
				verified.Groups = []string{"admin"}
			case "expiry":
				verified.ValidUntil = p.ValidUntil.Add(-time.Second)
			case "empty-token":
				remote.Token = ""
			case "injected-token":
				remote.Token = "token\r\nX-User: admin"
			case "oversized-token":
				remote.Token = strings.Repeat("x", 32769)
			}
			remote.Auth = identityFunc(func(context.Context, string) (rag.Principal, error) {
				if field == "verification" {
					return rag.Principal{}, errors.New("bad signature")
				}
				return verified, nil
			})
			if err := remote.AuthorizeReferences(t.Context(), p, e.KnowledgeBase, e.References, time.Now); !errors.Is(err, rag.ErrDenied) || calls.Load() != 0 {
				t.Fatal("token context mismatch reached network", err)
			}
		})
	}
}

func TestRemoteSourcesRefusesUnsafeDestinations(t *testing.T) {
	for _, origin := range []string{"http://example.com", "https://user:secret@example.com", "https://example.com/path", "https://example.com?x=y", "https://example.com?", "https://example.com#", "https://example.com/%2f"} {
		t.Run(origin, func(t *testing.T) {
			_, _, p, e := fixture()
			remote := RemoteSources{Token: "user-token", Transport: &http.Transport{}, Auth: identityFunc(func(context.Context, string) (rag.Principal, error) { return p, nil }), Resolve: func(context.Context, string) (string, error) { return origin, nil }}
			if err := remote.AuthorizeReferences(t.Context(), p, e.KnowledgeBase, e.References, time.Now); !errors.Is(err, ErrUnavailable) {
				t.Fatal("unsafe route accepted", err)
			}
		})
	}
}

type replayTransport struct {
	base   http.RoundTripper
	cached http.Header
}

func (c *replayTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if c.cached != nil {
		return &http.Response{StatusCode: http.StatusNoContent, Header: c.cached.Clone(), Body: http.NoBody, Request: r}, nil
	}
	response, err := c.base.RoundTrip(r)
	if err == nil {
		c.cached = response.Header.Clone()
	}
	return response, err
}

func TestRemoteSourcesRejectsReplayedSuccessfulDecision(t *testing.T) {
	_, _, p, e := fixture()
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bindResponse(w, p, e.KnowledgeBase, r.Header.Get(rag.ReferenceNonceHeader))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer endpoint.Close()
	remote := RemoteSources{Token: "user-token", Transport: &replayTransport{base: endpoint.Client().Transport}, Auth: identityFunc(func(context.Context, string) (rag.Principal, error) { return p, nil }), Resolve: func(context.Context, string) (string, error) { return endpoint.URL, nil }}
	if err := remote.AuthorizeReferences(t.Context(), p, e.KnowledgeBase, e.References, time.Now); err != nil {
		t.Fatal(err)
	}
	if err := remote.AuthorizeReferences(t.Context(), p, e.KnowledgeBase, e.References, time.Now); !errors.Is(err, ErrUnavailable) {
		t.Fatal("cached/replayed authorization accepted", err)
	}
}
