package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/audit"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

type auditFunc func(audit.Event) error

func (f auditFunc) Append(e audit.Event) error { return f(e) }

func TestAuditReleaseBoundary(t *testing.T) {
	for _, mode := range []string{"success", "missing", "full", "source-failure", "release-failure", "expires-during-spool", "config-during-spool"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now()
			upstreamCalls := 0
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamCalls++
				if strings.HasSuffix(r.URL.Path, "/embeddings") {
					_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,2]}]}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": []any{map[string]any{"id": "chunk-id", "payload": map[string]any{"tenant": "tenant-bank", "knowledge_base": "kb", "document": "doc-id", "groups": []string{"risk"}, "acl_checked_at": now.UnixMilli(), "text": "private-source"}}}}})
			}))
			defer upstream.Close()
			k := Knowledge{Name: "kb", EmbeddingModel: "embed", Dimensions: 2}
			// Leave a small valid window; a blocked fsync must not extend authorization.
			expiry := now.Add(time.Hour)
			if mode == "expires-during-spool" {
				expiry = now.Add(rag.MaxRequestDuration + 150*time.Millisecond)
			}
			spool := testAudit(t)
			if mode == "full" {
				spool.MaxBytes = 1
			}
			events := []audit.Event{}
			sink := auditFunc(func(e audit.Event) error {
				events = append(events, e)
				if mode == "source-failure" && strings.HasSuffix(e.Action, ".source") || mode == "release-failure" && strings.HasSuffix(e.Action, ".release") {
					return errors.New("disk unavailable")
				}
				if strings.HasSuffix(e.Action, ".release") {
					if mode == "expires-during-spool" {
						timer := time.NewTimer(time.Until(expiry.Add(-rag.MaxRequestDuration)) + 10*time.Millisecond)
						defer timer.Stop()
						select {
						case <-timer.C:
						case <-t.Context().Done():
							return t.Context().Err()
						}
					}
					if mode == "config-during-spool" {
						k.Suspended = true
					}
				}
				return spool.Append(e)
			})
			s := Server{Tenant: "tenant-bank", Audit: sink, Auth: authenticator(func(context.Context, string) (rag.Principal, error) {
				return rag.Principal{Tenant: "tenant-bank", Subject: "alice", Groups: []string{"risk"}, ValidUntil: expiry}, nil
			}), Knowledge: func() (Knowledge, error) { return k, nil }, Gateway: rag.JSONClient{BaseURL: upstream.URL, Transport: upstream.Client().Transport}, Index: rag.Qdrant{Collection: "kb", Client: rag.JSONClient{BaseURL: upstream.URL, Transport: upstream.Client().Transport}}}
			if mode == "missing" {
				s.Audit = nil
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/search", strings.NewReader(`{"query":"private-question"}`))
			req.Header.Set("Authorization", "Bearer private-token")
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			if mode == "success" {
				if w.Code != 200 || len(events) != 4 || events[1].Resource != "chunk-id" {
					t.Fatalf("missing durable authorization: %d %#v", w.Code, events)
				}
			} else if w.Code == 200 || strings.Contains(w.Body.String(), "private-") {
				t.Fatalf("audit failure released content: %d %s", w.Code, w.Body.String())
			}
			if (mode == "missing" || mode == "full") && upstreamCalls != 0 {
				t.Fatal("unaudited model/index request")
			}
			b, _ := json.Marshal(events)
			if strings.Contains(string(b), "private-") {
				t.Fatal("content entered audit")
			}
		})
	}
}

func TestAuditRestartDelivery(t *testing.T) {
	dir := t.TempDir()
	received := []audit.Event{}
	fail := true
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cozyai" || r.Header.Get("Authorization") != "Bearer receiver-token" {
			t.Error("wrong audit destination or identity")
		}
		var batch []audit.Event
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error(err)
		}
		received = append(received, batch...)
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	c, err := audit.New(dir, receiver.URL, "receiver-token")
	if err != nil {
		t.Fatal(err)
	}
	e := audit.Event{ID: "request/source/chunk", Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "cozyai.workbench", Action: "knowledge.search.source", Actor: "alice", Organization: "tenant-bank", Resource: "chunk"}
	if err = c.Append(e); err != nil {
		t.Fatal(err)
	}
	if err = c.Flush(t.Context()); err == nil {
		t.Fatal("receiver failure lost")
	}
	c, err = audit.New(dir, receiver.URL, "receiver-token")
	if err != nil {
		t.Fatal(err)
	}
	fail = false
	if err = c.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 0 || len(received) != 2 || received[0].ID != received[1].ID {
		t.Fatal("restart lost stable event or spool not drained")
	}
}
