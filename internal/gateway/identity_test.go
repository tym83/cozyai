package gateway

import (
	"net/http"
	"testing"

	"github.com/tym83/cozyai/internal/identity"
)

func TestCorporateMeteringParity(t *testing.T) {
	s, key, rec := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`))
	}))
	s.Corporate = &identity.Requests{Tokens: fixedAuth{}}
	for _, token := range []string{key, "corporate-token"} {
		w := request(s, token, "/v1/chat/completions", `{"model":"model"}`)
		if w.Code != 200 {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
	}
	if len(rec.events) != 2 {
		t.Fatalf("events %+v", rec.events)
	}
	if rec.events[0].InputTokens != rec.events[1].InputTokens || rec.events[0].OutputTokens != rec.events[1].OutputTokens || rec.events[1].User != "admin" {
		t.Fatalf("accounting mismatch %+v", rec.events)
	}
}
