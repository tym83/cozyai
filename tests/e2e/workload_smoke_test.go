//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// This probe validates nested TLS before inference workloads need the route.
func TestP_WorkloadTLS(t *testing.T) {
	if suite.dir == "" {
		t.Skip("stand access disabled")
	}
	r := &result{ID: "P-TLS", Status: "pass", Started: time.Now().UTC(), Threshold: "both customer HTTPS routes return exact fixture identity with trusted TLS", Measured: map[string]any{}, Evidence: []string{}}
	suite.results[r.ID] = r
	t.Cleanup(func() {
		r.Finished = time.Now().UTC()
		if t.Failed() {
			r.Status = "fail"
		}
	})
	raw, err := os.ReadFile("fixtures/workers.lock.json")
	if err != nil {
		t.Fatal(err)
	}
	images := map[string]string{}
	if json.Unmarshal(raw, &images) != nil || images["2.4.1"] == "" {
		t.Fatal("locked worker image missing")
	}
	for _, customer := range []string{"aicust1", "aicust2"} {
		t.Run(customer, func(t *testing.T) {
			ns := "tenant-" + customer
			name := fmt.Sprintf("e2e-tls-%d", time.Now().UnixNano())
			host := name + "." + customer + ".workshop.aenix.io"
			label := map[string]any{"ai.aenix.io/e2e": name}
			meta := func() map[string]any { return map[string]any{"name": name, "namespace": ns, "labels": label} }
			code := "from http.server import BaseHTTPRequestHandler,HTTPServer\nclass H(BaseHTTPRequestHandler):\n def do_GET(self):\n  self.send_response(200); self.end_headers(); self.wfile.write(b'" + name + "')\nHTTPServer(('0.0.0.0',8080),H).serve_forever()"
			ingressMeta := meta()
			ingressMeta["annotations"] = map[string]any{"cert-manager.io/cluster-issuer": "letsencrypt-prod"}
			items := []any{
				map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": meta(), "spec": map[string]any{"automountServiceAccountToken": false, "containers": []any{map[string]any{"name": "echo", "image": images["2.4.1"], "command": []any{"python", "-c", code}, "resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "32Mi"}, "limits": map[string]any{"memory": "96Mi"}}}}}},
				map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta(), "spec": map[string]any{"selector": label, "ports": []any{map[string]any{"port": int64(8080)}}}},
				map[string]any{"apiVersion": "networking.k8s.io/v1", "kind": "Ingress", "metadata": ingressMeta, "spec": map[string]any{"ingressClassName": "nginx", "tls": []any{map[string]any{"hosts": []any{host}, "secretName": name}}, "rules": []any{map[string]any{"host": host, "http": map[string]any{"paths": []any{map[string]any{"path": "/", "pathType": "Prefix", "backend": map[string]any{"service": map[string]any{"name": name, "port": map[string]any{"number": int64(8080)}}}}}}}}}},
			}
			payload, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
			t.Cleanup(func() {
				if _, err := cp(customer, nil, "-n", ns, "delete", "pod,service,ingress,certificate,secret", name, "--ignore-not-found", "--wait=false"); err != nil {
					t.Error("TLS fixture cleanup failed")
				}
			})
			if _, err = cp(customer, payload, "apply", "--validate=false", "-f", "-"); err != nil {
				t.Fatal(err)
			}
			poll(t, "TLS echo pod ready", 3*time.Minute, func() bool {
				b, e := cp(customer, nil, "-n", ns, "get", "pod", name, "-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
				return e == nil && string(b) == "True"
			})
			workloadTLS(t, ns, "ai.aenix.io/e2e="+name)
			poll(t, "verified nested HTTPS identity", time.Minute, func() bool {
				ctx, c := context.WithTimeout(context.Background(), 10*time.Second)
				defer c()
				status, body, e := exchange(ctx, "https://"+host, "/", "GET", "", nil)
				return e == nil && status == 200 && strings.TrimSpace(string(body)) == name
			})
			r.Measured[customer] = map[string]any{"certificateReady": true, "identityValid": true, "host": host}
		})
	}
}

// Independent audit must be observable before any outage or clock change.
func TestP_IndependentAudit(t *testing.T) {
	if suite.dir == "" {
		t.Skip("stand access disabled")
	}
	r := &result{ID: "P-AUDIT", Status: "pass", Started: time.Now().UTC(), Threshold: "both customer API servers provide independently audited workload lifetimes", Measured: map[string]any{}, Evidence: []string{}}
	suite.results[r.ID] = r
	t.Cleanup(func() {
		r.Finished = time.Now().UTC()
		if t.Failed() {
			r.Status = "fail"
		}
	})
	for _, tenant := range []string{"tenant-aicust1", "tenant-aicust2"} {
		t.Run(tenant, func(t *testing.T) {
			records := independentLifetimes(t, tenant, time.Now().Add(-time.Hour), time.Now())
			r.Measured[tenant] = len(records)
			if len(records) == 0 {
				t.Fatal("no independent audit lifetimes; first run workload TLS smoke to create an audited fixture")
			}
			for _, record := range records {
				if len(record.AuditIDs) == 0 {
					t.Fatal("lifetime has no source audit IDs")
				}
			}
		})
	}
}
