//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func sandboxFixture(t *testing.T, warm int64) *crFixture {
	raw, err := os.ReadFile("fixtures/workers.lock.json")
	if err != nil {
		t.Fatal(err)
	}
	images := map[string]string{}
	if json.Unmarshal(raw, &images) != nil || !strings.Contains(images["sandbox"], "@sha256:") {
		t.Fatal("sandbox image digest is not pinned")
	}
	return createCR(t, "tenant-aicust1", "sandboxpools", "SandboxPool", map[string]any{"image": images["sandbox"], "resources": map[string]any{"cpu": "100m", "memory": "128Mi"}, "warmPool": map[string]any{"size": warm, "replenishPerMinute": int64(20)}, "runtime": "runc", "idleTimeout": "10m", "maxLifetime": "30m"})
}

func sandboxWarm(t *testing.T, f *crFixture, count int64) {
	poll(t, "sandbox warm capacity", 5*time.Minute, func() bool {
		obj := f.get()
		n, _, _ := unstructured.NestedInt64(obj.Object, "status", "warm")
		generation, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
		return n >= count && generation == obj.GetGeneration()
	})
}

type sandboxSession struct{ tenant, path, token string }

func claimSandbox(t *testing.T, f *crFixture, key string) sandboxSession {
	t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	code, raw, err := tenantRequest(ctx, f.tenant, key, "POST", "/v1/sandboxes", map[string]any{"pool": f.name})
	if err != nil || code != 202 {
		t.Fatalf("sandbox claim HTTP %d", code)
	}
	var response struct{ ID, Token string }
	if json.Unmarshal(raw, &response) != nil || response.ID == "" || response.Token == "" {
		t.Fatal("invalid sandbox claim")
	}
	session := sandboxSession{f.tenant, "/v1/sandboxes/" + f.tenant + "/" + response.ID, response.Token}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		code, _, err := tenantRequest(ctx, session.tenant, session.token, "DELETE", session.path, nil)
		if err != nil || (code != 204 && code != 404 && code != 410) {
			t.Error("sandbox cleanup failed")
		}
	})
	return session
}

func (s sandboxSession) ready(t *testing.T) {
	poll(t, "claimed sandbox ready", 2*time.Minute, func() bool {
		ctx, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		code, _, err := tenantRequest(ctx, s.tenant, s.token, "GET", s.path, nil)
		if err != nil {
			return false
		}
		if code != 200 && code != 503 {
			t.Fatalf("sandbox readiness HTTP %d", code)
		}
		return code == 200
	})
}

func (s sandboxSession) exec(t *testing.T, command ...string) string {
	t.Helper()
	ctx, c := context.WithTimeout(context.Background(), time.Minute)
	defer c()
	code, raw, err := tenantRequest(ctx, s.tenant, s.token, "POST", s.path+"/exec", map[string]any{"command": command})
	if err != nil || code != 200 {
		t.Fatalf("sandbox exec HTTP %d", code)
	}
	scan := bufio.NewScanner(bytes.NewReader(raw))
	var out strings.Builder
	exit := false
	for scan.Scan() {
		var frame struct {
			Type, Data string
			Code       int
		}
		if json.Unmarshal(scan.Bytes(), &frame) != nil {
			t.Fatal("invalid exec frame")
		}
		if frame.Type == "stdout" {
			out.WriteString(frame.Data)
		}
		if frame.Type == "exit" {
			exit = true
			if frame.Code != 0 {
				t.Fatalf("sandbox command exit %d", frame.Code)
			}
		}
	}
	if scan.Err() != nil || !exit {
		t.Fatal("sandbox stream truncated")
	}
	return out.String()
}

func sandboxIsolation(t *testing.T, r *result) {
	f := sandboxFixture(t, 2)
	f.patch(map[string]any{"egress": map[string]any{"allowedDomains": []any{"example.org"}}})
	sandboxWarm(t, f, 2)
	key, _, _ := issueKey(t, f.tenant, nil, nil)
	start := time.Now()
	first := claimSandbox(t, f, key)
	first.ready(t)
	latency := time.Since(start)
	r.Measured["warmClaimSeconds"] = latency.Seconds()
	if latency >= 2*time.Second {
		t.Error("warm claim exceeded 2 seconds")
	}
	if strings.TrimSpace(first.exec(t, "python", "-c", "print(6*7)")) != "42" {
		t.Fatal("sandbox execution failed")
	}
	script := `import json,os,socket
targets=[('allowed-domain','example.org',443),('gateway-ip','95.217.172.133',443),('denied-domain','example.com',443),('gateway','ai.workshop.aenix.io',443),('api','kubernetes.default.svc',443),('metadata','169.254.169.254',80)]
result={}
errors={}
for name,host,port in targets:
 try:
  with socket.create_connection((host,port),timeout=3): result[name]=True
 except OSError as error:
  result[name]=False
  errors[name]=type(error).__name__+':'+str(error.errno)
result['service-account-token']=os.path.exists('/var/run/secrets/kubernetes.io/serviceaccount/token')
print(json.dumps({'access':result,'errors':errors}))`
	raw := first.exec(t, "python", "-c", script)
	var network struct {
		Access map[string]bool
		Errors map[string]string
	}
	if json.Unmarshal([]byte(raw), &network) != nil || len(network.Access) != 7 {
		t.Fatal("invalid sandbox network evidence")
	}
	observed := network.Access
	r.Measured["networkAccess"] = observed
	r.Measured["networkErrors"] = network.Errors
	if !observed["allowed-domain"] {
		t.Error("sandbox allowed-domain positive control failed")
	}
	for target, allowed := range observed {
		if target != "allowed-domain" && allowed {
			t.Error("sandbox isolation failed", target)
		}
	}
	second := claimSandbox(t, f, key)
	second.ready(t)
	ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
	defer c()
	code, _, err := tenantRequest(ctx, second.tenant, first.token, "POST", second.path+"/exec", map[string]any{"command": []string{"python", "-c", "print(42)"}})
	r.Measured["foreignTokenHTTP"] = code
	if err != nil || (code != 401 && code != 403) {
		t.Error("foreign sandbox token did not fail authorization")
	}
}

func sandboxQuota(t *testing.T, r *result) {
	f := sandboxFixture(t, 0)
	var ns string
	poll(t, "sandbox workload namespace", 3*time.Minute, func() bool {
		ns, _, _ = unstructured.NestedString(f.get().Object, "status", "workload", "namespace")
		return ns != ""
	})
	raw, err := cp("aicust1", nil, "-n", ns, "get", "pods", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	var list struct{ Items []json.RawMessage }
	if json.Unmarshal(raw, &list) != nil {
		t.Fatal("invalid pod list")
	}
	limit := len(list.Items) + 2
	quota := map[string]any{"apiVersion": "v1", "kind": "ResourceQuota", "metadata": map[string]any{"name": f.name, "namespace": ns}, "spec": map[string]any{"hard": map[string]string{"pods": strconv.Itoa(limit)}}}
	raw, _ = json.Marshal(quota)
	if _, err = cp("aicust1", raw, "apply", "--validate=false", "-f", "-"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := cp("aicust1", nil, "-n", ns, "delete", "resourcequota", f.name, "--ignore-not-found"); err != nil {
			t.Error(err)
		}
	})
	f.patch(map[string]any{"warmPool": map[string]any{"size": int64(2), "replenishPerMinute": int64(20)}})
	sandboxWarm(t, f, 2)
	key, _, _ := issueKey(t, f.tenant, nil, nil)
	for i := 0; i < 2; i++ {
		s := claimSandbox(t, f, key)
		s.ready(t)
	}
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	code, body, err := tenantRequest(ctx, f.tenant, key, "POST", "/v1/sandboxes", map[string]any{"pool": f.name})
	if err != nil {
		t.Fatal(err)
	}
	if code != 202 && code != 429 && code != 503 {
		t.Fatalf("excess claim HTTP %d", code)
	}
	var extra struct{ ID, Token string }
	if code == 202 {
		if json.Unmarshal(body, &extra) != nil || extra.ID == "" {
			t.Fatal("invalid queued claim")
		}
		t.Cleanup(func() {
			ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
			defer c()
			_, _, _ = tenantRequest(ctx, f.tenant, extra.Token, "DELETE", "/v1/sandboxes/"+f.tenant+"/"+extra.ID, nil)
		})
	}
	maxPods := 0
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		raw, err = cp("aicust1", nil, "-n", ns, "get", "pods", "-o", "json")
		if err != nil || json.Unmarshal(raw, &list) != nil {
			t.Fatal("quota observation failed")
		}
		if len(list.Items) > maxPods {
			maxPods = len(list.Items)
		}
		if len(list.Items) > limit {
			t.Fatal("sandbox pool exceeded real Kubernetes quota")
		}
	}
	if code == 202 {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		status, _, err := tenantRequest(ctx, f.tenant, extra.Token, "GET", "/v1/sandboxes/"+f.tenant+"/"+extra.ID, nil)
		if err != nil || status != 503 {
			t.Error("excess sandbox did not remain queued")
		}
	}
	r.Measured["quotaPods"] = limit
	r.Measured["maxObservedPods"] = maxPods
	r.Measured["excessClaimHTTP"] = code
}
func init() { drivers["C5"] = sandboxIsolation; drivers["C6"] = sandboxQuota }
