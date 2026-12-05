package contentlog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tym83/cozyai/internal/store/pgtest"
)

func TestPostgresOutboxRetriesStableIDs(t *testing.T) {
	s := &Store{Pool: pgtest.Pool(t)}
	ctx := t.Context()
	for range 100 {
		if err := s.Audit(ctx, "filter.failure.open", "gateway", "tenant", "model"); err != nil {
			t.Fatal(err)
		}
	}
	fail := true
	seen := map[string]bool{}
	var first []Event
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing collector token")
		}
		var events []Event
		if err := json.NewDecoder(r.Body).Decode(&events); err != nil {
			t.Fatal(err)
		}
		if fail {
			first = events
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		for _, e := range events {
			seen[e.ID] = true
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(token, []byte("test-token"), 0o600) // #nosec G703 -- Path is supplied by the isolated test runner, never an HTTP caller.
	f := Forwarder{Store: s, URL: server.URL, TokenFile: token, Client: HTTPClient()}
	if err := f.Forward(ctx); err == nil {
		t.Fatal("collector outage ignored")
	}
	fail = false
	if err := f.Forward(ctx); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 100 || len(first) != 100 {
		t.Fatalf("events=%d first=%d", len(seen), len(first))
	}
	for _, e := range first {
		if !seen[e.ID] {
			t.Fatal("retry changed event ID")
		}
	}
	if fixture := os.Getenv("COZYAI_AUDIT_CONTRACT_FIXTURE"); fixture != "" {
		payload, err := json.Marshal(first)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(fixture, payload, 0o600); err != nil { // #nosec G703 -- Path is supplied by the isolated test runner, never an HTTP caller.
			t.Fatal(err)
		}
	}
	var pending int
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM guardrail_audit_outbox WHERE delivered_at IS NULL").Scan(&pending); err != nil || pending != 0 {
		t.Fatal(pending, err)
	}
}
