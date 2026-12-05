package health

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestIdentity(t *testing.T) {
	for _, component := range []string{"serverless", "gateway", "meter"} {
		t.Run(component, func(t *testing.T) {
			w := httptest.NewRecorder()
			Identity(component)(w, httptest.NewRequestWithContext(t.Context(), "GET", "/healthz", nil))
			var body struct{ Component, Status string }
			if json.Unmarshal(w.Body.Bytes(), &body) != nil || w.Code != 200 || body.Component != component || body.Status != "ok" {
				t.Fatalf("invalid identity: %s", w.Body.String())
			}
		})
	}
}
