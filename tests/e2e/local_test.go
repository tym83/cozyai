//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalCatalog(t *testing.T) {
	scenarios := catalog()
	if len(scenarios) != 39 {
		t.Fatalf("got %d scenarios, want 39", len(scenarios))
	}
	seen := map[string]bool{}
	for _, s := range scenarios {
		if seen[s.ID] || s.Threshold == "" || s.Steps == "" || len(s.Components) == 0 {
			t.Fatalf("invalid scenario %s", s.ID)
		}
		seen[s.ID] = true
		if drivers[s.ID] == nil {
			t.Fatalf("scenario %s has no executable driver", s.ID)
		}
	}
}

func TestLocalNamespaceGuard(t *testing.T) {
	for _, ns := range []string{"default", "tenant-root", "tenant-acme", "kube-system", ""} {
		if _, err := kube(ns, "get", "pods"); err == nil {
			t.Fatalf("allowed %q", ns)
		}
	}
}

func TestLocalHTTPRedirectDoesNotLeakKey(t *testing.T) {
	reached := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer source.Close()
	code, _, err := exchange(context.Background(), source.URL, "/", "GET", "secret", nil)
	if err != nil || code != 302 || reached {
		t.Fatalf("redirect leaked credentials: code=%d error=%v reached=%v", code, err, reached)
	}
}

func TestLocalHTTPBoundedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(strings.Repeat("x", (4<<20)+1))) }))
	defer server.Close()
	if _, _, err := exchange(context.Background(), server.URL, "/", "GET", "secret", nil); err == nil {
		t.Fatal("accepted oversized body")
	}
}

func TestLocalDeployedFeatureRunsWithoutSourceCheckout(t *testing.T) {
	previousComponents, previousImages := suite.components, suite.images
	t.Cleanup(func() { suite.components, suite.images = previousComponents, previousImages })
	for _, state := range []string{"ready", "deployment absent", "deployment not ready"} {
		suite.components = map[string]string{"controller": state}
		suite.images = map[string]string{"controller": "registry.example/controller@sha256:unknown-locally"}
		if got := componentState("controller/serverless"); got != state {
			t.Fatalf("feature readiness=%q, deployment=%q", got, state)
		}
	}
}
