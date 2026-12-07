package registry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

func TestDraftCannotBecomeApproval(t *testing.T) {
	var v Version
	_ = json.Unmarshal([]byte(`{"name":"credit","version":"3","run_id":"run","status":"READY","tags":[{"key":"cozyai.oci","value":"registry.bank/weights@sha256:`+strings.Repeat("a", 64)+`"},{"key":"cozyai.format","value":"safetensors"}]}`), &v)
	m, err := Candidate(v, "tenant-bank-nonprod", "credit-v3")
	if err != nil {
		t.Fatal(err)
	}
	if m.Status.Digest != "" || m.Spec.TrustRemoteCode || !m.Spec.Signing.Required {
		t.Fatal("candidate bypasses supply chain")
	}
	if _, err = ApprovalPayload(m, "bank", "nonprod", "review version"); err == nil {
		t.Fatal("unscanned draft approved")
	}
	m.Generation = 2
	m.Status.ObservedGeneration = 2
	m.Status.Phase = api.ModelReady
	m.Status.Digest = "sha256:" + strings.Repeat("b", 64)
	p, err := ApprovalPayload(m, "bank", "nonprod", "review version")
	if err != nil {
		t.Fatal(err)
	}
	if p["desired"].(map[string]any)["digest"] != m.Status.Digest {
		t.Fatal("trusted MLflow digest instead of scanner digest")
	}
	if _, err = ApprovalPayload(m, "other", "nonprod", "review"); err == nil {
		t.Fatal("cross-organization approval")
	}
	m.Status.ObservedGeneration = 1
	if _, err = ApprovalPayload(m, "bank", "nonprod", "review"); err == nil {
		t.Fatal("stale scan approved")
	}
	v.Tags[1].Value = "pickle"
	if _, err = Candidate(v, "tenant-bank-nonprod", "credit"); err == nil {
		t.Fatal("executable artifact allowed")
	}
}

func TestMLflowExplicitVersion(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("version") != "3" || r.Header.Get("Authorization") != "Bearer user" {
			t.Error("lost version or user")
		}
		_, _ = w.Write([]byte(`{"model_version":{"name":"credit","version":"3","run_id":"r","status":"READY"}}`))
	}))
	defer s.Close()
	c := Client{BaseURL: s.URL, Token: "user", Transport: s.Client().Transport}
	if _, err := c.Get(t.Context(), "credit", "3"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(t.Context(), "credit", "latest"); err == nil {
		t.Fatal("mutable version accepted")
	}
}
