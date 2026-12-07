package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tym83/cozyai/internal/workbench/worker"
)

func TestProgressEndpointRejectsUnstartedRuntimeWithoutContent(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handler := progressHandler(ctx, &worker.Progress{})
	for _, path := range []string{"/readyz", "/healthz"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
		if response.Code != http.StatusServiceUnavailable || response.Body.Len() != 0 || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("health leaked content or accepted unstarted runtime")
		}
	}
}

func TestProbeModeDoesNotLoadProjectedCredentials(t *testing.T) {
	err := run([]string{"--probe-ready", "--probe-live", "--config=/missing", "--credentials=/missing"})
	if err == nil || err.Error() != "incompatible ingestion modes" {
		t.Fatalf("probe read credentials: %v", err)
	}
}
