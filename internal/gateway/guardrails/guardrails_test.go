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
	}{{"allow", `{"action":"allow"}`, 200, false, false}, {"mask", `{"action":"mask","body":{"text":"redacted"}}`, 200, false, false}, {"block", `{"action":"block"}`, 200, false, true}, {"closed", `{}`, 503, false, true}, {"open", `{}`, 503, true, false}, {"invalid", `{"action":"mask"}`, 200, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			h := &HTTP{URL: srv.URL, FailOpen: tc.open}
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
