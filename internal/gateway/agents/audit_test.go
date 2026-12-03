package agents

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/audit"
)

func TestDurableAuditReplayAfterReplicaReplacement(t *testing.T) {
	var events []audit.Event
	fail := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer audit-token" {
			t.Error("missing audit auth")
		}
		if fail {
			w.WriteHeader(503)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&events); err != nil {
			t.Error(err)
		}
		w.WriteHeader(202)
	}))
	defer server.Close()
	root := t.TempDir()
	dir := filepath.Join(root, "old-pod", "agent-audit")
	c, err := audit.New(dir, server.URL, "audit-token")
	if err != nil {
		t.Fatal(err)
	}
	a := AEPAudit{Client: c}
	e := Event{ID: "request", Time: time.Now().UTC(), Tenant: "tenant", Agent: "analyst", KeyID: "key", Subject: "alice", Resource: "data/read", Phase: "dispatch", Outcome: "authorized"}
	if err = a.Record(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatal("event not persisted")
	}
	raw, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "audit-token") {
		t.Fatal("credential leaked")
	}
	if err = ReplayAudit(t.Context(), root, server.URL, "audit-token"); err == nil {
		t.Fatal("collector failure ignored")
	}
	fail = false
	if err = ReplayAudit(t.Context(), root, server.URL, "audit-token"); err != nil {
		t.Fatal(err)
	}
	entries, _ = os.ReadDir(dir)
	if len(entries) != 0 || len(events) != 1 || events[0].Actor != "alice" || events[0].Details.KeyID != "key" || events[0].Version != "aep.audit/v1" {
		t.Fatal(entries, events)
	}
	c.MaxBytes = 1
	s, k, _, m := fixture(t)
	s.Audit = a
	if w := request(s, k, toolBody, "tools/call"); w.Code != 503 || m.calls != 0 {
		t.Fatal("full audit admitted call", w.Code, m.calls)
	}
}
