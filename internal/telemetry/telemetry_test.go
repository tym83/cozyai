package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/resource"
)

func TestOTLPThreeSignalsAndHTTPPrivacy(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]byte{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reader io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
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
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	caFile := filepath.Join(t.TempDir(), "corporate-ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", caFile)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	old := slog.Default()
	defer slog.SetDefault(old)
	shutdown, err := Init(t.Context(), "test")
	if err != nil {
		t.Fatal(err)
	}
	h := HTTP("test.request", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := slog.Default()
		logger.InfoContext(r.Context(), "request complete")
		w.(http.Flusher).Flush()
	}))
	req := httptest.NewRequestWithContext(t.Context(), "POST", "https://example.test/private-secret-path?token=secret-query", bytes.NewBufferString("secret-prompt"))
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

func TestStartReturnsConfigurationError(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_SDK_DISABLED", "false")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "missing-value")
	shutdown, err := Start("test")
	if !errors.Is(err, resource.ErrPartialResource) || shutdown != nil {
		t.Fatalf("invalid configuration must return its cause without exiting: shutdown=%v err=%v", shutdown != nil, err)
	}
}
