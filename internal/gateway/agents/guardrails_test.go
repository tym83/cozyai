package agents

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/tym83/cozyai/internal/gateway/guardrails"
)

func TestAgentFilterRequiresStrictInspection(t *testing.T) {
	hook := guardFunc(func(_ context.Context, r guardrails.Request) (guardrails.Decision, error) {
		if !r.Strict {
			t.Fatal("agent request can fail open")
		}
		return guardrails.Decision{Action: "allow"}, nil
	})
	if _, err := filter(t.Context(), hook, "tenant", "model", "tool_arguments", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
}
