package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRFC8693(t *testing.T) {
	calls := 0
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{"grant_type": "urn:ietf:params:oauth:grant-type:token-exchange", "subject_token": "subject", "actor_token": "actor", "subject_token_type": accessTokenType, "actor_token_type": accessTokenType, "requested_token_type": accessTokenType, "audience": "bank-data", "scope": "mcp:read"} {
			if r.Form.Get(k) != v {
				t.Errorf("%s=%s", k, r.Form.Get(k))
			}
		}
		u, p, ok := r.BasicAuth()
		if !ok || u != "client" || p != "secret" {
			t.Error("missing client auth")
		}
		fmt.Fprintf(w, `{"access_token":"exchanged","token_type":"Bearer","issued_token_type":%q,"expires_in":60,"scope":"mcp:read"}`, accessTokenType)
	}))
	defer ts.Close()
	x := TokenExchange{URL: ts.URL, ClientID: "client", ClientSecret: "secret", ActorToken: "actor", Client: ts.Client()}
	token, err := x.Exchange(t.Context(), "subject", "bank-data", "mcp:read")
	if err != nil || token != "exchanged" || calls != 1 {
		t.Fatal(token, err, calls)
	}
	x.URL = "http://insecure"
	if _, err = x.Exchange(t.Context(), "subject", "bank-data", "mcp:read"); err == nil {
		t.Fatal("insecure exchange allowed")
	}
}
func TestExchangeRejectsMalformedAndRedirect(t *testing.T) {
	for _, body := range []string{`{}`, `{"access_token":"a","token_type":"Bearer","issued_token_type":"wrong","expires_in":60}`, `{"access_token":"a","token_type":"Bearer","issued_token_type":"urn:ietf:params:oauth:token-type:access_token","expires_in":-1}`, `redirect`} {
		t.Run(body, func(t *testing.T) {
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if body == "redirect" {
					http.Redirect(w, r, "https://evil.bank", 307)
					return
				}
				fmt.Fprint(w, body)
			}))
			defer ts.Close()
			x := TokenExchange{URL: ts.URL, ClientID: "client", ClientSecret: "secret", ActorToken: "actor", Client: ts.Client()}
			if _, err := x.Exchange(t.Context(), "subject", "bank-data", "mcp:read"); err == nil {
				t.Fatal("accepted invalid response")
			}
		})
	}
}
func TestMCPJSONAndSSE(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprint(sse), func(t *testing.T) {
			calls := 0
			closed := false
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer delegated" || r.Header.Get("MCP-Protocol-Version") != protocolVersion {
					t.Error("missing delegated headers")
				}
				if r.Method == "DELETE" {
					closed = true
					w.WriteHeader(204)
					return
				}
				var msg struct {
					ID     string          `json:"id"`
					Method string          `json:"method"`
					Params json.RawMessage `json:"params"`
				}
				if json.NewDecoder(r.Body).Decode(&msg) != nil {
					t.Fatal("bad JSON")
				}
				if msg.Method == "notifications/initialized" {
					w.WriteHeader(202)
					return
				}
				result := `{"content":[{"type":"text","text":"safe"}]}`
				if msg.Method == "initialize" {
					result = `{"protocolVersion":"2025-11-25"}`
					w.Header().Set("Mcp-Session-Id", "session")
				} else {
					calls++
					if msg.Method != "tools/call" || r.Header.Get("Mcp-Session-Id") != "session" || !strings.Contains(string(msg.Params), `"name":"read"`) {
						t.Error("bad call")
					}
				}
				payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":%s}`, msg.ID, result)
				if sse {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
				} else {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, payload)
				}
			}))
			defer ts.Close()
			b, err := (MCPClient{Client: ts.Client()}).Call(t.Context(), ts.URL, "delegated", "read", json.RawMessage(`{}`))
			if err != nil || calls != 1 || !closed || !strings.Contains(string(b), "safe") {
				t.Fatal(string(b), err, calls, closed)
			}
		})
	}
}
func TestRPCRejectsServerAuthority(t *testing.T) {
	for _, b := range []string{`{"jsonrpc":"2.0","id":"x","method":"sampling/createMessage"}`, `{"jsonrpc":"2.0","id":"other","result":{}}`, `{"jsonrpc":"2.0","id":"x","error":{"code":-1}}`} {
		if _, _, err := decodeRPC([]byte(b), "x"); err == nil {
			t.Fatal("accepted", b)
		}
	}
}
func TestProviderTransport(t *testing.T) {
	for _, provider := range []string{"internal", "azure", "bedrock"} {
		t.Run(provider, func(t *testing.T) {
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var v map[string]any
				if json.NewDecoder(r.Body).Decode(&v) != nil {
					t.Error("bad JSON")
				}
				if provider == "azure" {
					if r.Header.Get("api-key") != "credential" || r.Header.Get("Authorization") != "" {
						t.Error("bad Azure auth")
					}
				} else if r.Header.Get("Authorization") != "Bearer credential" {
					t.Error("bad bearer")
				}
				if provider == "bedrock" {
					if v["system"] == nil || v["inferenceConfig"] == nil || v["model"] != nil {
						t.Error("bad Converse body")
					}
					fmt.Fprint(w, `{"output":{"message":{"content":[{"text":"answer"}]}},"usage":{"inputTokens":4,"outputTokens":2}}`)
				} else {
					if v["model"] != "model" || v["stream"] != false {
						t.Error("bad chat body")
					}
					fmt.Fprint(w, `{"choices":[{"message":{"content":"answer"}}]}`)
				}
			}))
			defer ts.Close()
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "provider", Namespace: "tenant"}, Data: map[string][]byte{"token": []byte("credential")}}).Build()
			route := ai.AgentModelRoute{Provider: provider, URL: ts.URL, Model: "model", Credential: ai.ExternalSecretRef{Name: "provider", Key: "token"}}
			b, retry, err := (HTTPModels{Reader: reader, Client: ts.Client()}).Call(t.Context(), "tenant", route, []Message{{Role: "system", Content: "trusted"}, {Role: "user", Content: "question"}})
			if err != nil || retry || !strings.Contains(string(b), "answer") {
				t.Fatal(string(b), retry, err)
			}
			if _, _, err = (HTTPModels{Reader: reader, Client: ts.Client()}).Call(t.Context(), "other", route, nil); err == nil {
				t.Fatal("cross tenant credential read")
			}
		})
	}
}
func TestAuditReplay(t *testing.T) {
	calls := 0
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Error("bad audit auth")
		}
		if calls == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(202)
	}))
	defer ts.Close()
	a := &AuditSpool{Dir: t.TempDir(), URL: ts.URL, Token: "token", Client: ts.Client()}
	if err := a.Record(context.Background(), Event{ID: "call", Phase: "received"}); err != nil {
		t.Fatal(err)
	}
	if a.Flush(t.Context()) == nil {
		t.Fatal("failed receiver acknowledged")
	}
	entries, _ := os.ReadDir(a.Dir)
	if len(entries) != 1 {
		t.Fatal("event lost")
	}
	if err := a.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries, _ = os.ReadDir(a.Dir)
	if len(entries) != 0 {
		t.Fatal("ack not removed")
	}
}
