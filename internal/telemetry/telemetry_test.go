package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestOTLPThreeSignalsAndHTTPPrivacy(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reader io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer gz.Close()
			reader = gz
		}
		b, err := io.ReadAll(reader)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		seen[r.URL.Path] = append(seen[r.URL.Path], b...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(200)
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	old := slog.Default()
	defer slog.SetDefault(old)
	shutdown, err := Init(t.Context(), "test")
	if err != nil {
		t.Fatal(err)
	}
	h := HTTP("test.request", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slog.InfoContext(r.Context(), "request complete")
		w.(http.Flusher).Flush()
	}))
	req := httptest.NewRequest("POST", "https://example.test/private-secret-path?token=secret-query", bytes.NewBufferString("secret-prompt"))
	req.Header.Set("Authorization", "Bearer secret-token")
	h.ServeHTTP(httptest.NewRecorder(), req)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{"/v1/traces", "/v1/logs", "/v1/metrics"} {
		b := seen[path]
		if len(b) == 0 {
			t.Errorf("no %s exported", path)
		}
		for _, secret := range []string{"secret-token", "secret-prompt", "private-secret-path", "secret-query"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s leaked %s", path, secret)
			}
		}
	}
}
func TestDisabled(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	shutdown, err := Init(t.Context(), "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
