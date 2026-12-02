package inferenceproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuthenticatedStreamingAndRotation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	token := strings.Repeat("a", 64)
	if err := os.WriteFile(file, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("backend token leaked to model")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: ok\n\n")
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	server := httptest.NewServer(Handler(file, target))
	defer server.Close()
	for _, tc := range []struct {
		path, token string
		status      int
	}{{"/v1/chat/completions", "", 401}, {"/v1/chat/completions", "wrong", 401}, {"/v1/chat/completions", token, 200}, {"/metrics", token, 404}, {"/healthz", "", 200}} {
		req, _ := http.NewRequest("GET", server.URL+tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("%s: %d %s", tc.path, resp.StatusCode, body)
		}
		if tc.path == "/v1/chat/completions" && tc.status == 200 && string(body) != "data: ok\n\n" {
			t.Fatal("stream changed")
		}
	}
	if err := os.WriteFile(file, []byte(strings.Repeat("b", 64)), 0600); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", server.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatal("old token accepted after rotation")
	}
}

func TestMetricsListenerDoesNotExposeInference(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			t.Errorf("unexpected upstream path %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, "requests_total 1\n")
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	handler := MetricsHandler(target)
	for _, tc := range []struct {
		method, path string
		status       int
	}{{"GET", "/metrics", 200}, {"GET", "/v1/models", 404}, {"POST", "/v1/completions", 405}, {"GET", "/metrics/../v1/models", 404}} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(tc.method, tc.path, nil))
		if recorder.Code != tc.status {
			t.Fatalf("%s %s: %d", tc.method, tc.path, recorder.Code)
		}
	}
}
