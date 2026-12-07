package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

func TestLocalSourcesUsesCurrentCallerAndConfiguration(t *testing.T) {
	var revoked atomic.Bool
	var calls atomic.Int32
	now := time.Now()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("consistency") != "all" || r.Header.Get("Authorization") != "" {
			t.Error("local adapter leaked identity token or lost consistency")
		}
		groups := []string{"risk"}
		if revoked.Load() {
			groups = []string{"other"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": []any{map[string]any{"id": "chunk", "payload": map[string]any{"tenant": "bank", "knowledge_base": "kb", "document": "doc", "groups": groups, "acl_checked_at": now.UnixMilli(), "text": "private source"}}}}})
	}))
	defer upstream.Close()
	k := Knowledge{Name: "kb", AISystem: "system"}
	var actors []string
	var afterAudit func()
	s := &Server{
		Tenant: "bank", Knowledge: func() (Knowledge, error) { return k, nil },
		Index: rag.Qdrant{Collection: "kb", Client: rag.JSONClient{BaseURL: upstream.URL, Transport: upstream.Client().Transport}},
		Audit: referenceAudit(func(e audit.Event) error {
			actors = append(actors, e.Actor)
			if e.Action == "knowledge.references.checked" && afterAudit != nil {
				afterAudit()
			}
			return nil
		}),
	}
	alice := rag.Principal{Tenant: "bank", Subject: "alice", Groups: []string{"risk"}, ValidUntil: now.Add(time.Hour)}
	bob := alice
	bob.Subject, bob.Groups = "bob", []string{"other"}
	digest := sha256.Sum256([]byte("private source"))
	refs := []rag.Reference{{ID: "chunk", Document: "doc", SHA256: hex.EncodeToString(digest[:])}}
	for _, p := range []rag.Principal{alice, bob, alice} {
		err := s.AuthorizeReferences(t.Context(), p, k.Name, refs, time.Now)
		if p.Subject == "bob" && !errors.Is(err, rag.ErrDenied) || p.Subject == "alice" && err != nil {
			t.Fatal("caller access confused", err)
		}
	}
	if calls.Load() != 5 || len(actors) != 6 || actors[2] != "bob" || actors[4] != "alice" {
		t.Fatal("identity/audit cached")
	}
	before := calls.Load()
	other := alice
	other.Tenant = "other"
	if !errors.Is(s.AuthorizeReferences(t.Context(), other, k.Name, refs, time.Now), rag.ErrDenied) || !errors.Is(s.AuthorizeReferences(t.Context(), alice, "other", refs, time.Now), rag.ErrDenied) || calls.Load() != before {
		t.Fatal("cross-scope lookup reached index")
	}
	afterAudit = func() { revoked.Store(true) }
	if !errors.Is(s.AuthorizeReferences(t.Context(), alice, k.Name, refs, time.Now), rag.ErrDenied) {
		t.Fatal("post-audit revocation ignored")
	}
	revoked.Store(false)
	afterAudit = func() { k.Suspended = true }
	if !errors.Is(s.AuthorizeReferences(t.Context(), alice, k.Name, refs, time.Now), ErrSourceAuthorizationUnavailable) {
		t.Fatal("config changed during audit")
	}
	k.Suspended = false
	s.Audit = referenceAudit(func(audit.Event) error { return errors.New("audit unavailable") })
	before = calls.Load()
	if !errors.Is(s.AuthorizeReferences(t.Context(), alice, k.Name, refs, time.Now), ErrSourceAuthorizationUnavailable) || calls.Load() != before {
		t.Fatal("audit failure reached index")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(s.AuthorizeReferences(ctx, alice, k.Name, refs, time.Now), ErrSourceAuthorizationUnavailable) {
		t.Fatal("expired request accepted")
	}
}
