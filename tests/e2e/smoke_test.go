//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestP_PublicSurface(t *testing.T) {
	if suite.dir == "" {
		t.Skip("stand access disabled")
	}
	r := &result{ID: "P", Status: "pass", Started: time.Now().UTC(), Threshold: "public TLS valid; health=200; anonymous serverless/meter requests=401", Measured: map[string]any{}, Evidence: []string{}}
	suite.results["P"] = r
	t.Cleanup(func() {
		r.Finished = time.Now().UTC()
		if t.Failed() {
			r.Status = "fail"
		}
	})
	for _, probe := range []struct {
		path, method string
		status       int
	}{
		{"/healthz/serverless", "GET", 200},
		{"/healthz/meter", "GET", 200},
		{"/healthz/gateway", "GET", 200},
		{"/healthz/controller", "GET", 200},
		{"/healthz/pod-access", "GET", 200},
		{"/healthz/sandbox-api", "GET", 200},
		{"/v2/e2e-invalid/run", "POST", 401},
		{"/internal/meter/v1/intervals", "POST", 401},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		code, body, err := exchange(ctx, "https://ai.workshop.aenix.io", probe.path, probe.method, "", strings.NewReader("{}"))
		cancel()
		r.Measured[probe.path] = code
		if err != nil {
			r.Reason = "public HTTPS request failed; TLS verification is mandatory"
			t.Error(err)
			continue
		}
		if strings.HasPrefix(probe.path, "/healthz/") && code == 200 {
			var identity struct{ Component, Status string }
			want := strings.TrimPrefix(probe.path, "/healthz/")
			if json.Unmarshal(body, &identity) != nil || identity.Component != want || identity.Status != "ok" {
				t.Errorf("%s returned a generic or wrong-component health body", probe.path)
			}
		}
		if code != probe.status {
			t.Errorf("%s returned %d, want %d", probe.path, code, probe.status)
		}
	}
}
