package connectors

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func confluenceFixture(t *testing.T, handler http.Handler) *Confluence {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	source, err := NewConfluence(ConfluenceConfig{Endpoint: server.URL, SpaceID: "7", Tenant: "tenant-bank", KnowledgeBase: "policies", Reader: Credential{AccessKey: "reader", SecretKey: "reader-private"}, Groups: map[string]Credential{"/bank/risk": {AccessKey: "risk", SecretKey: "risk-private"}, "/bank/other": {AccessKey: "other", SecretKey: "other-private"}}}, server.Client().Transport.(*http.Transport))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(source.Close)
	return source
}

func confluencePage(id string) map[string]any {
	return map[string]any{"id": id, "status": "current", "spaceId": "7", "version": map[string]any{"number": 1}}
}

func TestConfluenceAuthoritativeViewAndImmutableRevision(t *testing.T) {
	for _, mode := range []string{"allowed", "revoked", "changed", "after-fetch", "foreign-space", "archived", "expired-auth", "redirect", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			var readerCalls, storageCalls atomic.Int64
			source := confluenceFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, _, ok := r.BasicAuth()
				if !ok || r.Method != http.MethodGet || r.URL.Path != "/wiki/api/v2/pages/42" || r.Header.Get("Atl-Confluence-With-Admin-Key") != "" {
					t.Error("invalid source request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if user == "other" || mode == "revoked" && user != "reader" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if mode == "expired-auth" && user == "risk" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				page := confluencePage("42")
				if user == "reader" {
					readerCalls.Add(1)
				}
				if mode == "changed" && readerCalls.Load() >= 2 || mode == "after-fetch" && readerCalls.Load() >= 4 {
					page["version"] = map[string]any{"number": 2}
				}
				if mode == "foreign-space" {
					page["spaceId"] = "8"
				}
				if mode == "archived" {
					page["status"] = "archived"
				}
				if r.URL.Query().Get("body-format") == "storage" {
					storageCalls.Add(1)
					if user != "reader" {
						t.Error("group probes fetched document bodies")
					}
					if mode == "redirect" {
						w.Header().Set("Location", "https://foreign.invalid/private")
						w.WriteHeader(http.StatusTemporaryRedirect)
						return
					}
					value := "<p>public fixture</p>"
					if mode == "oversized" {
						value = strings.Repeat("x", MaxSourceBytes+1)
					}
					page["body"] = map[string]any{"storage": map[string]string{"representation": "storage", "value": value}}
				}
				_ = json.NewEncoder(w).Encode(page)
			}))
			started := time.Now().UTC()
			snapshot, err := source.Fetch(t.Context(), confluenceKey("42"), "1")
			switch mode {
			case "allowed":
				if err != nil || string(snapshot.Bytes) != "<p>public fixture</p>" || snapshot.Format != "html" || len(snapshot.SHA256) != 64 || len(snapshot.ACL.Groups) != 1 || snapshot.ACL.Groups[0] != "/bank/risk" || snapshot.ACL.CheckedAt.Before(started) {
					t.Fatal("invalid source snapshot", err)
				}
			case "revoked":
				if err != nil || len(snapshot.Bytes) != 0 || len(snapshot.ACL.Groups) != 0 || storageCalls.Load() != 0 {
					t.Fatal("revoked content fetched", err)
				}
			default:
				if err == nil {
					t.Fatal("unsafe source snapshot accepted")
				}
			}
		})
	}
}

func TestConfluenceDiscoveryCheckpointAndScope(t *testing.T) {
	var requests atomic.Int64
	source := confluenceFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		query := r.URL.Query()
		if r.URL.Path != "/wiki/api/v2/pages" || query.Get("space-id") != "7" || query.Get("sort") != "id" || query.Get("status") != "current" || query.Get("limit") != "250" || query.Get("body-format") != "" {
			t.Error("unbounded or unscoped inventory")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if query.Get("cursor") == "next" {
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{confluencePage("43")}})
			return
		}
		next := "/wiki/api/v2/pages?cursor=next&space-id=7&sort=id&status=current&limit=250"
		w.Header().Set("Link", "<"+next+`>; rel="next"`)
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{confluencePage("9"), confluencePage("42")}, "_links": map[string]string{"next": next}})
	}))
	refs, next, err := source.Discover(t.Context(), "", 1000)
	if err != nil || len(refs) != 2 || refs[0].Key >= refs[1].Key || next <= refs[1].Key {
		t.Fatal("non-monotonic source checkpoint", err)
	}
	resumed, done, err := source.Discover(t.Context(), next, 1000)
	if err != nil || done != "" || len(resumed) != 1 || resumed[0].Key <= next {
		t.Fatal("inventory did not resume", err)
	}
	before := requests.Load()
	if _, _, err := source.Discover(t.Context(), "private-malformed-cursor", 1000); err == nil || requests.Load() != before {
		t.Fatal("invalid cursor reached source")
	}
}

func TestConfluenceDiscoveryRejectsUnsafePages(t *testing.T) {
	for _, mode := range []string{"cross-origin", "wrong-space", "duplicate", "unsorted", "version", "disagree", "expired", "initial-400"} {
		t.Run(mode, func(t *testing.T) {
			source := confluenceFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if mode == "expired" || mode == "initial-400" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				first, second := confluencePage("9"), confluencePage("42")
				next := "/wiki/api/v2/pages?cursor=next"
				switch mode {
				case "cross-origin":
					next = "https://foreign.invalid/wiki/api/v2/pages?cursor=next"
				case "wrong-space":
					first["spaceId"] = "8"
				case "duplicate":
					second["id"] = "9"
				case "unsorted":
					first["id"] = "50"
				case "version":
					first["version"] = nil
				case "disagree":
					w.Header().Set("Link", `</wiki/api/v2/pages?cursor=different>; rel="next"`)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{first, second}, "_links": map[string]string{"next": next}})
			}))
			cursor := ""
			if mode == "expired" {
				cursor = fmt.Sprintf("%s:0000000001:%s", confluenceKey("1"), base64.RawURLEncoding.EncodeToString([]byte("expired")))
			}
			_, _, err := source.Discover(t.Context(), cursor, 1000)
			if err == nil {
				t.Fatal("unsafe inventory accepted")
			}
			if errors.Is(err, ErrCursorExpired) != (mode == "expired") {
				t.Fatal("wrong cursor expiration classification", err)
			}
		})
	}
}

func TestConfluenceRejectsUnsafeConfiguration(t *testing.T) {
	for _, change := range []func(*ConfluenceConfig){
		func(c *ConfluenceConfig) { c.Endpoint = "http://wiki.example" },
		func(c *ConfluenceConfig) { c.Endpoint = "https://wiki.example/path" },
		func(c *ConfluenceConfig) { c.SpaceID = "07" },
		func(c *ConfluenceConfig) { c.Groups = nil },
		func(c *ConfluenceConfig) { c.Groups["/risk"] = c.Reader },
		func(c *ConfluenceConfig) { c.Reader.SessionToken = "unsupported" },
		func(c *ConfluenceConfig) { c.Reader.AccessKey = "user:password" },
	} {
		config := ConfluenceConfig{Endpoint: "https://wiki.example", SpaceID: "7", Tenant: "bank", KnowledgeBase: "kb", Reader: Credential{AccessKey: "reader", SecretKey: "private"}, Groups: map[string]Credential{"/risk": {AccessKey: "risk", SecretKey: "private"}}}
		change(&config)
		if source, err := NewConfluence(config, nil); err == nil {
			source.Close()
			t.Fatal("unsafe source configuration accepted")
		}
	}
}
