package service

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/workbench/rag"
)

type authenticator func(context.Context, string) (rag.Principal, error)

func (f authenticator) Authenticate(c context.Context, s string) (rag.Principal, error) {
	return f(c, s)
}
func TestSearchBoundary(t *testing.T) {
	now := time.Now().UTC()
	var logs bytes.Buffer
	calls := 0
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			if r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("X-Tenant") != "tenant-bank" {
				t.Error("identity not forwarded")
			}
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,2]}]}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": []any{map[string]any{"id": "c", "payload": map[string]any{"tenant": "tenant-bank", "knowledge_base": "kb", "document": "d", "groups": []string{"risk"}, "acl_checked_at": now.UnixMilli(), "text": "private-document-text"}}}}})
	}))
	defer upstream.Close()
	server := Server{Tenant: "tenant-bank", Auth: authenticator(func(_ context.Context, token string) (rag.Principal, error) {
		return rag.Principal{Tenant: "tenant-bank", Subject: "alice", Groups: []string{"risk"}, ValidUntil: now.Add(time.Hour)}, nil
	}),
		Knowledge: func() (Knowledge, error) { return Knowledge{Name: "kb", EmbeddingModel: "embed", Dimensions: 2}, nil }, Gateway: rag.JSONClient{BaseURL: upstream.URL, Transport: upstream.Client().Transport}, Index: rag.Qdrant{Client: rag.JSONClient{BaseURL: upstream.URL, Transport: upstream.Client().Transport}, Collection: "bank"}, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	for _, tc := range []struct {
		name, body, token string
		status            int
	}{
		{"search", `{"query":"private-query"}`, "token", 200},
		{"anonymous", `{"query":"q"}`, "", 401},
		{"spoof groups", `{"query":"q","groups":["admin"]}`, "token", 400},
		{"spoof tenant", `{"query":"q","tenant":"other"}`, "token", 400},
		{"unbounded", `{"query":"q","limit":101}`, "token", 400},
		{"trailing body", `{"query":"q"} {}`, "token", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/v1/search", strings.NewReader(tc.body))
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	if calls != 2 {
		t.Fatalf("unauthorized upstream calls: %d", calls)
	}
	for _, secret := range []string{"private-query", "private-document-text", "token"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("content in audit: %s", logs.String())
		}
	}
	if !strings.Contains(logs.String(), "alice") {
		t.Fatal("missing audit identity")
	}
}
