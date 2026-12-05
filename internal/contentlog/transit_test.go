package contentlog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestTransitTokenRotationAndStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "first"
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != want {
			t.Error("stale token")
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"ciphertext": "vault:v1:opaque"}})
	}))
	defer srv.Close()
	c := Transit{URL: srv.URL, TokenFile: path, Client: HTTPClient()}
	if _, err := c.Encrypt(t.Context(), "key", []byte("secret")); err != nil {
		t.Fatal(err)
	}
	want = "second"
	_ = os.WriteFile(path, []byte(want), 0o600)
	if _, err := c.Encrypt(t.Context(), "key", nil); err != nil {
		t.Fatal(err)
	}
	status = 403
	if _, err := c.Encrypt(t.Context(), "key", nil); err == nil {
		t.Fatal("authorization failure ignored")
	}
	status = 404
	if err := c.Destroy(t.Context(), "key"); err != nil {
		t.Fatal("delete must be idempotent", err)
	}
}
