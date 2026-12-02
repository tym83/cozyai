//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func networkIsolation(t *testing.T, r *result, source string) {
	t.Helper()
	target := "tenant-aicust1"
	if source == target {
		target = "tenant-aicust2"
	}
	cfg := execTarget(t, target)
	k, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pod, err := k.CoreV1().Pods("cozyai-e2e").Get(ctx, "role-exec", metav1.GetOptions{})
	if err != nil || net.ParseIP(pod.Status.PodIP) == nil {
		t.Fatal("network target is unavailable")
	}
	control, err := cp(strings.TrimPrefix(target, "tenant-"), nil, "-n", "cozyai-e2e", "exec", "role-exec", "--", "wget", "-q", "-O-", "http://127.0.0.1:8080")
	if err != nil || strings.TrimSpace(string(control)) != "cozyai-e2e" {
		t.Fatal("target network positive control failed")
	}
	name := fmt.Sprintf("e2e-net-%d", time.Now().UnixNano())
	cluster := strings.TrimPrefix(source, "tenant-")
	script := `public=$(curl --silent --max-time 15 -o /dev/null -w '%{http_code}' https://ai.workshop.aenix.io/healthz/gateway); private=$(curl --silent --max-time 5 -o /dev/null -w '%{http_code}' "$TARGET" || true); printf 'PUBLIC=%s PRIVATE=%s\n' "$public" "$private"; test "$public" = 200 && test "$private" = 000`
	obj := map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": name, "namespace": "cozyai-e2e"}, "spec": map[string]any{"automountServiceAccountToken": false, "restartPolicy": "Never", "activeDeadlineSeconds": 120, "containers": []any{map[string]any{"name": "probe", "image": "curlimages/curl:8.12.1", "command": []string{"sh", "-ec", script}, "env": []any{map[string]any{"name": "TARGET", "value": "http://" + pod.Status.PodIP + ":8080"}}, "resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}, "limits": map[string]any{"cpu": "100m", "memory": "64Mi"}}}}}}
	data, _ := json.Marshal(obj)
	_ = execTarget(t, source)
	if _, err = cp(cluster, data, "apply", "-f", "-"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := cp(cluster, nil, "-n", "cozyai-e2e", "delete", "pod", name, "--ignore-not-found", "--wait=false"); err != nil {
			t.Error(err)
		}
	})
	if _, err = cp(cluster, nil, "-n", "cozyai-e2e", "wait", "pod/"+name, "--for=jsonpath={.status.phase}=Succeeded", "--timeout=60s"); err != nil {
		t.Error("cross-plane network probe failed")
	}
	raw, err := cp(cluster, nil, "-n", "cozyai-e2e", "logs", name)
	if err != nil {
		t.Fatal(err)
	}
	r.Measured[source+"/network"] = strings.TrimSpace(string(raw))
	if strings.TrimSpace(string(raw)) != "PUBLIC=200 PRIVATE=000" {
		t.Error("cross-tenant network access or positive-control failure")
	}
}
