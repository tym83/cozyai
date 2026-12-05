package guardrails

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, body    string
		status        int
		open, wantErr bool
	}{{"allow", `{"action":"allow"}`, 200, false, false}, {"mask", `{"action":"mask","body":{"text":"redacted"}}`, 200, false, false}, {"block", `{"action":"block"}`, 200, false, true}, {"closed", `{}`, 503, false, true}, {"open-without-audit", `{}`, 503, true, true}, {"invalid", `{"action":"mask"}`, 200, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			h := &HTTP{URL: srv.URL}
			d, e := h.Check(context.Background(), Request{Phase: "pre", Body: []byte(`{}`)})
			if (e != nil) != tc.wantErr {
				t.Fatalf("decision %+v %v", d, e)
			}
			if tc.name == "block" && !errors.Is(e, ErrBlocked) {
				t.Fatal(e)
			}
		})
	}
}

func TestTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(100 * time.Millisecond):
		}
	}))
	defer srv.Close()
	h := &HTTP{URL: srv.URL, Timeout: time.Millisecond}
	if _, err := h.Check(context.Background(), Request{Body: []byte(`{}`)}); err == nil {
		t.Fatal("timeout ignored")
	}
}

func TestStrictRequestsNeverUseFailureFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer server.Close()
	fallback := 0
	hook := HTTP{URL: server.URL, Failure: func(context.Context, Request, error) (Decision, error) {
		fallback++
		return Decision{Action: "allow"}, nil
	}}
	if _, err := hook.Check(t.Context(), Request{Strict: true, Phase: "tool_result", Body: []byte(`{}`)}); err == nil || fallback != 0 {
		t.Fatal("strict request used fallback")
	}
	if decision, err := hook.Check(t.Context(), Request{Phase: "pre", Body: []byte(`{}`)}); err != nil || decision.Action != "allow" || fallback != 1 {
		t.Fatal("regular policy fallback changed")
	}
}
