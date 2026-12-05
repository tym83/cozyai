package enterprise

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGatewayKeyGrantsReadOnlyAndTenantScoped(t *testing.T) {
	foreign := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/admin/v1/keys" || r.Header.Get("X-Tenant") != "tenant-bank" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("incorrect request")
		}
		tenant := "tenant-bank"
		if foreign {
			tenant = "tenant-other"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []any{map[string]any{"name": "service", "id": "key-id", "tenant": tenant, "source": "api", "key": "MUST-NOT-EXPORT", "spec": map[string]any{"owner": map[string]any{"kind": "service", "name": "app"}, "allowedModels": []string{"credit"}}}}})
	}))
	defer server.Close()
	out, err := GatewayKeyGrants(t.Context(), server.Client(), server.URL, "test", "tenant-bank")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	if len(out) != 1 || strings.Contains(string(b), "MUST-NOT-EXPORT") || out[0].Owner.Name != "app" {
		t.Fatal(string(b))
	}
	foreign = true
	if _, err := GatewayKeyGrants(t.Context(), server.Client(), server.URL, "test", "tenant-bank"); err == nil {
		t.Fatal("foreign key accepted")
	}
	if _, err := GatewayKeyGrants(t.Context(), nil, "http://insecure", "test", "tenant-bank"); err == nil {
		t.Fatal("insecure URL accepted")
	}
}

func TestGatewayKeyGrantsNeverFollowsRedirects(t *testing.T) {
	called := false
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true; w.WriteHeader(http.StatusOK) }))
	defer target.Close()
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	if _, err := GatewayKeyGrants(t.Context(), source.Client(), source.URL, "sensitive-token", "tenant-bank"); err == nil {
		t.Fatal("redirect accepted")
	}
	if called {
		t.Fatal("bearer token forwarded to redirect target")
	}
}
