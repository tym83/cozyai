package agents

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

const protocolVersion = "2025-11-25"
const maxBody = 1 << 20

type ToolCaller interface {
	Call(context.Context, string, string, string, json.RawMessage) (json.RawMessage, error)
}
type MCPClient struct{ Client *http.Client }

// Call creates a short-lived upstream MCP session for one authorized call.
// Sessions are never shared between users, keys or agents. Side-effecting calls
// are never retried, including on an ambiguous transport failure.
func (m MCPClient) Call(ctx context.Context, endpoint, token, tool string, args json.RawMessage) (json.RawMessage, error) {
	if secureURL(endpoint) != nil || token == "" {
		return nil, ErrDenied
	}
	session := ""
	init, err := m.rpc(ctx, endpoint, token, &session, "initialize", map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "cozyai-agent-gateway", "version": "1"}}, true)
	if err != nil {
		return nil, err
	}
	if session != "" {
		defer m.closeSession(ctx, endpoint, token, session)
	}
	var negotiated struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(init, &negotiated) != nil || negotiated.ProtocolVersion != protocolVersion {
		return nil, ErrDenied
	}
	if _, err = m.rpc(ctx, endpoint, token, &session, "notifications/initialized", map[string]any{}, false); err != nil {
		return nil, err
	}
	return m.rpc(ctx, endpoint, token, &session, "tools/call", map[string]any{"name": tool, "arguments": args}, true)
}
func (m MCPClient) client() *http.Client {
	c := m.Client
	if c == nil {
		c = HTTPClient()
	}
	copyClient := *c
	copyClient.CheckRedirect = HTTPClient().CheckRedirect
	return &copyClient
}
func headers(r *http.Request, token, session string) {
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", protocolVersion)
	if session != "" {
		r.Header.Set("Mcp-Session-Id", session)
	}
}
func (m MCPClient) closeSession(ctx context.Context, endpoint, token, session string) {
	req, err := http.NewRequestWithContext(ctx, "DELETE", endpoint, nil)
	if err != nil {
		return
	}
	headers(req, token, session)
	res, err := m.client().Do(req)
	if err == nil {
		res.Body.Close()
	}
}
func (m MCPClient) rpc(ctx context.Context, endpoint, token string, session *string, method string, params any, response bool) (json.RawMessage, error) {
	id := uuid.NewString()
	envelope := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if response {
		envelope["id"] = id
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return nil, ErrDenied
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, ErrDenied
	}
	headers(req, token, *session)
	res, err := m.client().Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer res.Body.Close()
	if !response {
		if res.StatusCode != 202 && res.StatusCode != 204 {
			return nil, ErrUnavailable
		}
		return nil, nil
	}
	if res.StatusCode != 200 {
		return nil, ErrUnavailable
	}
	if method == "initialize" {
		v := res.Header.Get("Mcp-Session-Id")
		if len(v) > 256 {
			return nil, ErrDenied
		}
		*session = v
	}
	limited := io.LimitReader(res.Body, maxBody+1)
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		scan := bufio.NewScanner(limited)
		scan.Buffer(make([]byte, 4096), maxBody)
		var data []string
		for scan.Scan() {
			line := scan.Text()
			if line == "" {
				if len(data) > 0 {
					result, matched, err := decodeRPC([]byte(strings.Join(data, "\n")), id)
					if err != nil || matched {
						return result, err
					}
					data = nil
				}
				continue
			}
			if strings.HasPrefix(line, "data:") {
				data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
		return nil, ErrUnavailable
	}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		return nil, ErrUnavailable
	}
	b, err := io.ReadAll(limited)
	if err != nil || len(b) > maxBody {
		return nil, ErrUnavailable
	}
	out, matched, err := decodeRPC(b, id)
	if !matched {
		return nil, ErrUnavailable
	}
	return out, err
}
func decodeRPC(b []byte, id string) (json.RawMessage, bool, error) {
	var env struct {
		Version string          `json:"jsonrpc"`
		ID      string          `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
		Method  string          `json:"method"`
	}
	if json.Unmarshal(b, &env) != nil || env.Version != "2.0" {
		return nil, false, ErrUnavailable
	}
	// Reject upstream sampling/elicitation requests: these cannot acquire more authority.
	if env.Method != "" {
		if env.ID != "" {
			return nil, false, ErrDenied
		}
		return nil, false, nil
	}
	if env.ID != id {
		return nil, false, ErrUnavailable
	}
	if len(env.Error) > 0 || len(env.Result) == 0 {
		return nil, true, ErrUnavailable
	}
	return env.Result, true, nil
}
