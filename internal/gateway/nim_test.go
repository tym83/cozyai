package gateway

import (
	"encoding/json"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"io"
	"net/http"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"testing"
)

// NIM uses the same authenticated OpenAI route and usage journal as vLLM.
func TestNIMGatewayUsageAndRevocation(t *testing.T) {
	calls := 0
	s, key, rec := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("route: %s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["model"] != "model" {
			t.Errorf("NIM served name: %v", body["model"])
		}
		if r.Header.Get("NGC_API_KEY") != "" {
			t.Error("NGC credential leaked through gateway")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
	}))
	var endpoint api.InferenceEndpoint
	object := client.ObjectKey{Namespace: "tenant-a", Name: "ep"}
	if err := s.Router.Client.Get(t.Context(), object, &endpoint); err != nil {
		t.Fatal(err)
	}
	endpoint.Spec.Backend = api.BackendNIM
	if err := s.Router.Client.Update(t.Context(), &endpoint); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		response := request(s, key, "/v1/chat/completions", `{"model":"tenant-a/ep","messages":[{"role":"user","content":"OK?"}]}`)
		if response.Code != 200 {
			t.Fatalf("%d %s", response.Code, response.Body.String())
		}
	}
	if calls != 10 || len(rec.events) != 10 {
		t.Fatalf("calls=%d events=%d", calls, len(rec.events))
	}
	for _, event := range rec.events {
		if event.InputTokens != 3 || event.OutputTokens != 1 || event.Estimated || event.Tenant != "tenant-a" {
			t.Fatal(event)
		}
	}
	endpoint.Status.State = api.EndpointFailed
	endpoint.Status.Reason = api.ReasonUnapproved
	if err := s.Router.Client.Update(t.Context(), &endpoint); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		response := request(s, key, "/v1/chat/completions", `{"model":"model"}`)
		if response.Code != 403 {
			t.Fatalf("revocation: %d %s", response.Code, response.Body.String())
		}
	}
	if calls != 10 || len(rec.events) != 10 {
		t.Fatal("rejected requests reached runtime or usage journal")
	}
}
