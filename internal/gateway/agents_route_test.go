package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/tym83/cozyai/internal/gateway/agents"
)

type agentAuditCounter struct{ count int }

func (a *agentAuditCounter) Record(context.Context, agents.Event) error { a.count++; return nil }
func TestAgentRoutesAuthenticateBeforeDispatch(t *testing.T) {
	s, key, _ := setup(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("inference unexpectedly reached") }))
	audit := &agentAuditCounter{}
	s.Agents = &agents.Service{Audit: audit}
	if w := request(s, "invalid", "/v1/agents/analyst/tools/call", `{}`); w.Code != 401 || audit.count != 0 {
		t.Fatal(w.Code, audit.count)
	}
	if w := request(s, key, "/v1/agents/analyst/tools/call", `{}`); w.Code != 503 || audit.count != 2 {
		t.Fatal(w.Code, audit.count)
	}
}
