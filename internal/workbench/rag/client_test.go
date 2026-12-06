package rag

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGatewayMeteringTokenAndEmbeddingOrder(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer user-token" {
			t.Error("user token lost")
		}
		if r.URL.Path != "/v1/embeddings" {
			t.Error(r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] != "embedding" {
			t.Error(body)
		}
		_, _ = w.Write([]byte(`{"data":[{"index":1,"embedding":[3,4]},{"index":0,"embedding":[1,2]}]}`))
	}))
	defer server.Close()
	g := Gateway{Client: JSONClient{BaseURL: server.URL + "/v1", Token: "user-token", Transport: server.Client().Transport}, EmbeddingModel: "embedding", Dimensions: 2}
	out, err := g.Embed(t.Context(), []string{"a", "b"})
	if err != nil || out[0][0] != 1 {
		t.Fatalf("%v %v", out, err)
	}
	g.Dimensions = 3
	if _, err = g.Embed(t.Context(), []string{"a", "b"}); err == nil {
		t.Fatal("invalid dimensions accepted")
	}
}

func TestSearchPrefiltersAndRejectsIndexDisclosure(t *testing.T) {
	now := time.Now().UTC()
	p := Principal{Tenant: "bank", Subject: "u", Groups: []string{"risk"}, ValidUntil: now.Add(time.Hour)}
	tenant := "bank"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		f := body["filter"].(map[string]any)
		if len(f["must"].([]any)) != 4 {
			t.Error("mandatory prefilter absent")
		}
		if body["with_vector"] != false {
			t.Error("vectors exposed")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": []any{map[string]any{"id": "chunk", "payload": payload{Tenant: tenant, KnowledgeBase: "kb", Document: "d", Groups: p.Groups, CheckedAt: now.UnixMilli(), Text: "restricted"}}}}})
	}))
	defer server.Close()
	q := Qdrant{Client: JSONClient{BaseURL: server.URL, Transport: server.Client().Transport}, Collection: "organization"}
	if _, err := q.Search(t.Context(), p, "kb", []float64{1, 2}, 5, now); err != nil {
		t.Fatal(err)
	}
	tenant = "other-bank"
	if chunks, err := q.Search(t.Context(), p, "kb", []float64{1, 2}, 5, now); err == nil || len(chunks) > 0 {
		t.Fatal("index leaked another tenant")
	}
}

func TestHTTPFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"redirect", 302, ""}, {"unavailable", 503, "secret token in error"}, {"malformed", 200, "not JSON"}, {"oversized", 200, strings.Repeat("x", (8<<20)+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "https://evil.invalid")
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			c := JSONClient{BaseURL: server.URL, Transport: server.Client().Transport}
			var out any
			err := c.call(t.Context(), http.MethodPost, "/", nil, &out)
			if err == nil || strings.Contains(err.Error(), "secret token") {
				t.Fatalf("unsafe result: %v", err)
			}
		})
	}
	c := JSONClient{BaseURL: "http://insecure"}
	if err := c.call(t.Context(), "GET", "/", nil, nil); err == nil {
		t.Fatal("cleartext allowed")
	}
}

func TestIngestionRejectsStaleACL(t *testing.T) {
	q := Qdrant{Collection: "bank"}
	now := time.Now()
	c := Chunk{ID: "id", ACL: ACL{Tenant: "bank", KnowledgeBase: "kb", Document: "d", CheckedAt: now.Add(-15 * time.Minute)}}
	if err := q.Upsert(t.Context(), []Chunk{c}, [][]float64{{1}}, now); err == nil {
		t.Fatal("stale ingestion accepted")
	}
}
