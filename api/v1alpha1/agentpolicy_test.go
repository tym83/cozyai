package v1alpha1_test

import "testing"

func TestAgentPolicyAdmission(t *testing.T) {
	valid := M{"classification": "internal", "requestsPerMinute": 10, "bindings": []any{M{"keyID": "key", "tools": []any{M{"server": "bank", "tools": []any{"read"}}}}}}
	a := loadAdmission(t, "agentpolicies")
	if errs := a.admit(t, object("AgentPolicy", valid), nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, change := range []func(M){func(s M) { s["classification"] = "secret" }, func(s M) { s["requestsPerMinute"] = 0 }, func(s M) { s["bindings"] = []any{} }, func(s M) {
		s["routes"] = []any{M{"provider": "other", "url": "http://unsafe", "model": "m", "credential": M{"name": "n", "key": "k"}}}
	}} {
		bad := jsonObject(t, object("AgentPolicy", valid))
		change(bad["spec"].(map[string]any))
		if len(a.admit(t, bad, nil)) == 0 {
			t.Fatal("invalid agent policy admitted", bad)
		}
	}
	a = loadAdmission(t, "mcpservers")
	spec := M{"url": "https://bank.example/mcp", "audience": "bank", "tools": []any{"read"}}
	if errs := a.admit(t, object("MCPServer", spec), nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	spec["url"] = "http://bank.example/mcp"
	if len(a.admit(t, object("MCPServer", spec), nil)) == 0 {
		t.Fatal("HTTP MCP allowed")
	}
}
