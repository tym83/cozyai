package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

type referenceAudit func(audit.Event) error

func (f referenceAudit) Append(e audit.Event) error { return f(e) }

func TestReferenceAuthorizationBoundary(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		status int
	}{
		{"allowed", 204},
		{"anonymous", 401},
		{"wrong tenant", 403},
		{"spoof groups", 400},
		{"trailing body", 400},
		{"empty", 400},
		{"suspended", 503},
		{"audit failure", 503},
		{"revoked after audit", 403},
		{"changed config", 503},
		{"index outage", 503},
		{"bad nonce", 400},
		{"duplicate nonce", 400},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			now := time.Now()
			revoked, changed := false, false
			calls, events := 0, []audit.Event{}
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				if scenario.name == "index outage" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				groups := []string{"risk"}
				if revoked {
					groups = []string{"other"}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": []any{map[string]any{"id": "chunk", "payload": map[string]any{"tenant": "bank", "knowledge_base": "kb", "document": "doc", "groups": groups, "acl_checked_at": now.UnixMilli(), "text": "sensitive source"}}}}})
			}))
			defer upstream.Close()
			s := Server{
				Tenant: "bank", Auth: authenticator(func(_ context.Context, token string) (rag.Principal, error) {
					if token != "user-token" {
						t.Error("wrong identity")
					}
					tenant := "bank"
					if scenario.name == "wrong tenant" {
						tenant = "other"
					}
					return rag.Principal{Tenant: tenant, Subject: "alice", Groups: []string{"risk"}, ValidUntil: now.Add(time.Hour)}, nil
				}), Knowledge: func() (Knowledge, error) {
					return Knowledge{Name: "kb", Suspended: scenario.name == "suspended" || changed}, nil
				},
				Index: rag.Qdrant{Collection: "kb", Client: rag.JSONClient{BaseURL: upstream.URL, Transport: upstream.Client().Transport}},
				Audit: referenceAudit(func(e audit.Event) error {
					events = append(events, e)
					if scenario.name == "audit failure" {
						return errors.New("unavailable")
					}
					if e.Action == "knowledge.references.checked" {
						revoked = scenario.name == "revoked after audit"
						changed = scenario.name == "changed config"
					}
					return nil
				}),
			}
			digest := sha256.Sum256([]byte("sensitive source"))
			body := `{"references":[{"id":"chunk","document":"doc","sha256":"` + hex.EncodeToString(digest[:]) + `"}]}`
			switch scenario.name {
			case "spoof groups":
				body = `{"references":[],"groups":["admin"]}`
			case "trailing body":
				body += `{}`
			case "empty":
				body = `{"references":[]}`
			}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/references/authorize", strings.NewReader(body))
			if scenario.name != "anonymous" {
				r.Header.Set("Authorization", "Bearer user-token")
			}
			nonce := "01020304-1234-4567-89ab-010203040506"
			switch scenario.name {
			case "allowed":
				r.Header.Set(rag.ReferenceNonceHeader, nonce)
			case "bad nonce":
				r.Header.Set(rag.ReferenceNonceHeader, "bad")
			case "duplicate nonce":
				r.Header.Add(rag.ReferenceNonceHeader, nonce)
				r.Header.Add(rag.ReferenceNonceHeader, nonce)
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != scenario.status || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
			}
			if scenario.name == "allowed" && (calls != 2 || len(events) != 2 || w.Body.Len() != 0) {
				t.Fatal("missing repeated authorization/audit or response disclosed data")
			}
			identity := sha256.Sum256([]byte("alice"))
			for name, value := range map[string]string{rag.ReferenceKnowledgeHeader: "kb", rag.ReferenceTenantHeader: "bank", rag.ReferenceSubjectHeader: hex.EncodeToString(identity[:]), rag.ReferenceNonceHeader: nonce} {
				if scenario.status != 204 {
					value = ""
				}
				if w.Header().Get(name) != value {
					t.Fatal("authorization context binding missing or emitted on denial")
				}
			}
			if (scenario.status == 400 || scenario.status == 401 || scenario.name == "wrong tenant" || scenario.name == "audit failure" || scenario.name == "suspended") && calls != 0 {
				t.Fatal("unauthorized index access")
			}
			encoded, _ := json.Marshal(events)
			for _, secret := range []string{"sensitive source", "user-token", hex.EncodeToString(digest[:])} {
				if strings.Contains(string(encoded), secret) || strings.Contains(w.Body.String(), secret) {
					t.Fatal("content leaked")
				}
			}
		})
	}
}
