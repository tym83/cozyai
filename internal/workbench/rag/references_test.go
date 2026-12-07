package rag

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSavedReferencesRequireCurrentACLAndIdenticalEvidence(t *testing.T) {
	now := time.Now().UTC()
	digest := sha256.Sum256([]byte("saved evidence"))
	reference := Reference{ID: "chunk", Document: "document", SHA256: hex.EncodeToString(digest[:])}
	principal := Principal{Tenant: "bank", Subject: "alice", Groups: []string{"risk"}, ValidUntil: now.Add(time.Hour)}
	for _, scenario := range []string{"allowed", "revoked", "stale", "future", "tenant", "knowledge", "document", "content", "missing", "duplicate", "expired during read", "outage"} {
		t.Run(scenario, func(t *testing.T) {
			clock := now
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RequestURI() != "/collections/kb/points/scroll?consistency=all" || r.Method != http.MethodPost || r.Header.Get("api-key") != "reader" {
					t.Error("incorrect index request")
				}
				var body map[string]any
				if json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Fatal("invalid request body")
				}
				encoded, _ := json.Marshal(body)
				for _, predicate := range []string{"tenant", "bank", "knowledge_base", "groups", "risk", "acl_checked_at", "has_id", "chunk"} {
					if !strings.Contains(string(encoded), predicate) {
						t.Errorf("missing prefilter %s", predicate)
					}
				}
				if body["with_vector"] != false || body["limit"] != float64(1) {
					t.Error("unbounded read")
				}
				p := map[string]any{"tenant": "bank", "knowledge_base": "kb", "document": "document", "groups": []string{"risk"}, "acl_checked_at": now.UnixMilli(), "text": "saved evidence"}
				switch scenario {
				case "revoked":
					p["groups"] = []string{"other"}
				case "stale":
					p["acl_checked_at"] = now.Add(-MaxACLAge).UnixMilli()
				case "future":
					p["acl_checked_at"] = now.Add(time.Minute).UnixMilli()
				case "tenant":
					p["tenant"] = "other"
				case "knowledge":
					p["knowledge_base"] = "other"
				case "document":
					p["document"] = "other"
				case "content":
					p["text"] = "changed evidence"
				case "expired during read":
					clock = now.Add(time.Hour)
				case "outage":
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				points := []any{map[string]any{"id": "chunk", "payload": p}}
				if scenario == "missing" {
					points = nil
				}
				if scenario == "duplicate" {
					points = append(points, points[0])
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": points}})
			}))
			defer server.Close()
			q := Qdrant{Collection: "kb", Client: JSONClient{BaseURL: server.URL, APIKey: "reader", Transport: server.Client().Transport}}
			err := q.AuthorizeReferences(t.Context(), principal, "kb", []Reference{reference}, func() time.Time { return clock })
			if (err == nil) != (scenario == "allowed") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestSavedReferenceBoundsBeforeNetwork(t *testing.T) {
	now := time.Now()
	p := Principal{Tenant: "bank", Subject: "alice", Groups: []string{"risk"}, ValidUntil: now.Add(time.Hour)}
	good := Reference{ID: "chunk", Document: "document", SHA256: strings.Repeat("a", 64)}
	for _, refs := range [][]Reference{nil, {good, good}, make([]Reference, 101), {{ID: "chunk", Document: "document", SHA256: strings.Repeat("A", 64)}}, {{ID: "chunk", Document: "document", SHA256: "bad"}}, {{Document: "document", SHA256: good.SHA256}}, {{ID: "chunk", SHA256: good.SHA256}}} {
		if err := (Qdrant{}).AuthorizeReferences(t.Context(), p, "kb", refs, func() time.Time { return now }); !errors.Is(err, ErrDenied) {
			t.Fatalf("invalid references reached transport: %v", err)
		}
	}
}
