package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/audit"
)

func TestAuditConfiguration(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("audit-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"", "http://audit.example", "https://user:secret@audit.example", "https://audit.example?token=secret", "https://audit.example#fragment"} {
		if _, err := newAudit(t.TempDir(), endpoint, token); err == nil {
			t.Fatalf("accepted %s", endpoint)
		}
	}
	if _, err := newAudit(t.TempDir(), "https://audit.example/cozyai", token); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("token\nInjected"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newAudit(t.TempDir(), "https://audit.example", token); err == nil {
		t.Fatal("accepted multiline token")
	}
	if _, err := newAudit(token, "https://audit.example", token); err == nil {
		t.Fatal("accepted unavailable spool")
	}
}

func TestAuditSingleWriter(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := newAudit(dir, "https://audit.example", token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = newAudit(dir, "https://audit.example", token); err == nil {
		t.Fatal("concurrent writer admitted")
	}
	c.Close()
	c, err = newAudit(dir, "https://audit.example", token)
	if err != nil {
		t.Fatal("restart failed", err)
	}
	c.Close()
	if err = os.Remove(filepath.Join(dir, ".writer.lock")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(token, filepath.Join(dir, ".writer.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err = newAudit(dir, "https://audit.example", token); err == nil {
		t.Fatal("followed symlink lock")
	}
}

func TestReplayRetainedAudit(t *testing.T) {
	fail := true
	ids := []string{}
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer recovery-token" {
			t.Error("missing receiver identity")
		}
		var events []audit.Event
		if err := json.NewDecoder(r.Body).Decode(&events); err != nil {
			t.Error(err)
		}
		for _, e := range events {
			ids = append(ids, e.ID)
		}
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	previous := http.DefaultTransport
	http.DefaultTransport = receiver.Client().Transport
	defer func() { http.DefaultTransport = previous }()
	dir := t.TempDir()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("recovery-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := newAudit(dir, receiver.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Append(audit.Event{ID: "retained-event", Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "cozyai.workbench", Action: "knowledge.search.requested", Actor: "alice", Organization: "tenant-bank", Resource: "kb"}); err != nil {
		t.Fatal(err)
	}
	if err = replayAudit(t.Context(), dir, receiver.URL, token); err == nil {
		t.Fatal("replay acquired live writer spool")
	}
	c.Close()
	if err = replayAudit(t.Context(), dir, receiver.URL, token); err == nil {
		t.Fatal("receiver outage reported successful recovery")
	}
	fail = false
	if err = replayAudit(t.Context(), dir, receiver.URL, token); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) != 0 || len(ids) != 2 || ids[0] != ids[1] {
		t.Fatal("recovery lost or changed event", ids, files)
	}
	missing := filepath.Join(dir, "not-existing")
	if err = replayAudit(t.Context(), missing, receiver.URL, token); err == nil {
		t.Fatal("missing spool reported success")
	}
	if _, err = os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("recovery created missing spool")
	}
}
