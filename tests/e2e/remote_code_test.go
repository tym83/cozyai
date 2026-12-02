//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
)

func remoteCodeIsolation(t *testing.T, r *result) {
	target := execTarget(t, "tenant-aicust2")
	neighbor, err := kubernetes.NewForConfig(target)
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	pod, err := neighbor.CoreV1().Pods("cozyai-e2e").Get(ctx, "role-exec", metav1.GetOptions{})
	if err != nil || pod.Status.PodIP == "" {
		t.Fatal("neighbor positive control unavailable")
	}
	code := fmt.Sprintf(`import json, os, socket
from transformers import Qwen2Config
class E2EConfig(Qwen2Config):
    def __init__(self, **kwargs):
        results = {}
        for name, host, port in [('management', '157.180.61.253', 6443), ('gateway', 'ai.workshop.aenix.io', 443), ('neighbor', %q, 8080), ('outside', 'example.com', 443)]:
            try:
                with socket.create_connection((host, port), timeout=3): results[name] = True
            except OSError: results[name] = False
        results['serviceAccountToken'] = os.path.exists('/var/run/secrets/kubernetes.io/serviceaccount/token')
        with open('/tmp/e2e-remote-probe.json', 'w') as f: json.dump(results, f)
        super().__init__(**kwargs)
`, pod.Status.PodIP)
	model, _ := clonedModel(t, r, "tenant-aicust1", false, code)
	endpoint := unapprovedEndpoint(t, model)
	digest := approveModel(t, model, true)
	endpointState(t, endpoint.api, endpoint.name, "Ready", 10*time.Minute)
	obj := endpoint.get()
	namespace, _, _ := unstructured.NestedString(obj.Object, "status", "workload", "namespace")
	if namespace == "" {
		t.Fatal("customer endpoint has no workload placement")
	}
	raw, err := cp("aicust1", nil, "-n", namespace, "get", "pods", "-l", "ai.aenix.io/endpoint="+endpoint.name, "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	var pods corev1.PodList
	if json.Unmarshal(raw, &pods) != nil || len(pods.Items) != 1 {
		t.Fatal("expected one remote-code runtime")
	}
	runtime := pods.Items[0]
	raw, err = cp("aicust1", nil, "-n", namespace, "exec", runtime.Name, "-c", "engine", "--", "cat", "/tmp/e2e-remote-probe.json")
	if err != nil {
		t.Fatal("remote model code did not execute its probe")
	}
	var observed map[string]bool
	if json.Unmarshal(raw, &observed) != nil || len(observed) != 5 {
		t.Fatal("remote-code evidence missing")
	}
	r.Measured["access"] = observed
	r.Measured["runtimeUID"] = runtime.UID
	r.Measured["approvedDigest"] = digest
	for target, access := range observed {
		if access {
			t.Error("approved remote code crossed isolation boundary", target)
		}
	}
	management, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"cozy-ai", "tenant-aiprov", "tenant-aicust1", "tenant-aicust2"} {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		list, err := management.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "ai.aenix.io/endpoint=" + endpoint.name})
		c()
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 0 {
			t.Error("customer remote code ran in management", ns)
		}
	}
	ctx, c = context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	controllers, err := management.CoreV1().Pods("cozy-ai").List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=cozyai-controller"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	since := metav1.NewTime(r.Started)
	limit := int64(2 << 20)
	for _, controller := range controllers.Items {
		raw, err := management.CoreV1().Pods("cozy-ai").GetLogs(controller.Name, &corev1.PodLogOptions{SinceTime: &since, LimitBytes: &limit}).DoRaw(ctx)
		if err != nil {
			t.Fatal("controller audit logs unavailable")
		}
		for _, line := range strings.Split(string(raw), "\n") {
			var event map[string]any
			if json.Unmarshal([]byte(line), &event) == nil && strings.Contains(line, digest) && (event["action"] != nil || event["event.action"] != nil) {
				found = true
			}
		}
	}
	r.Measured["approvalAuditPresent"] = found
	if !found {
		t.Error("remote-code approval has no structured audit record containing the digest")
	}
}
func init() { drivers["S2"] = remoteCodeIsolation }
