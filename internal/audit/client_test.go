package audit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestDurableRetry(t *testing.T) {
	fail := true
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/cozyai" || r.Header.Get("Authorization") != "Bearer token" {
			t.Error("invalid request")
		}
		var e []Event
		if json.NewDecoder(r.Body).Decode(&e) != nil || len(e) != 1 || e[0].Version != Version {
			t.Error("invalid envelope")
		}
		if fail {
			w.WriteHeader(503)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	c, err := New(dir, server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	e := Event{Organization: "bank", ID: "request-1", Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "gateway", Action: "invoke", Actor: "key/1", Resource: "model/a"}
	if err = c.Append(e); err != nil {
		t.Fatal(err)
	}
	if err = c.Append(e); err != nil {
		t.Fatal(err)
	}
	if err = c.Flush(t.Context()); err == nil {
		t.Fatal("failure lost")
	}
	c, err = New(dir, server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	fail = false
	if err = c.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 || calls != 2 {
		t.Fatal("not replayed")
	}
	c.MaxBytes = 1
	if c.Append(e) == nil {
		t.Fatal("spool overflow ignored")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if c.Run(ctx) != context.Canceled {
		t.Fatal("cancellation")
	}
}
func TestInvalidAndConflict(t *testing.T) {
	c, _ := New(t.TempDir(), "http://localhost", "token")
	if c.Append(Event{}) == nil {
		t.Fatal("invalid accepted")
	}
	e := Event{Organization: "bank", ID: "x", Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "catalog", Actor: "u", Action: "read", Resource: "m"}
	if err := c.Append(e); err != nil {
		t.Fatal(err)
	}
	e.Action = "write"
	if c.Append(e) == nil {
		t.Fatal("conflict accepted")
	}
}
