//go:build e2e

package e2e

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const preemptionHandler = `import hashlib,hmac,json,os,signal,sys,time,urllib.request
def terminated(signum, frame):
 body=json.dumps({'id':os.environ['JOB_ID'],'status':'SIGTERM','signal':signum}).encode()
 signature='sha256='+hmac.new(bytes.fromhex(os.environ['SIGNING_KEY']),body,hashlib.sha256).hexdigest()
 for attempt in range(3):
  try:
   request=urllib.request.Request(os.environ['WEBHOOK'],data=body,headers={'Content-Type':'application/json','X-CozyAI-Signature':signature})
   with urllib.request.urlopen(request,timeout=5) as response: response.read()
   break
  except Exception: time.sleep(1)
 sys.exit(143)
signal.signal(signal.SIGTERM,terminated)
print('HANDLER_READY',flush=True)
time.sleep(900)
`

func kueueFairness(t *testing.T, r *result) {
	_ = execTarget(t, "tenant-aicust1")
	suffix := fmt.Sprintf("%x", time.Now().UnixNano())
	name := "e2e-kueue-" + suffix
	a, b := name+"-a", name+"-b"
	url, observe := webhookReceiver(t, "tenant-aicust1")
	management, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
	defer c()
	root, err := management.CoreV1().Secrets("cozy-ai").Get(ctx, "cozyai-serverless", metav1.GetOptions{})
	if err != nil {
		t.Fatal("webhook fixture signing secret unavailable")
	}
	mac := hmac.New(sha256.New, root.Data["COZYAI_WEBHOOK_SECRET"])
	_, _ = mac.Write([]byte("tenant-aicust1"))
	signing := hex.EncodeToString(mac.Sum(nil))
	objects := []any{map[string]any{"apiVersion": "kueue.x-k8s.io/v1beta2", "kind": "Cohort", "metadata": map[string]any{"name": name}}, map[string]any{"apiVersion": "kueue.x-k8s.io/v1beta2", "kind": "ResourceFlavor", "metadata": map[string]any{"name": name}, "spec": map[string]any{"nodeLabels": map[string]any{"kubernetes.io/os": "linux"}}}}
	for index, ns := range []string{a, b} {
		priority := int64(10)
		if index == 1 {
			priority = 100
		}
		objects = append(objects, map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": ns, "labels": map[string]any{"ai.aenix.io/managed": "true", "ai.aenix.io/e2e": name}}}, map[string]any{"apiVersion": "scheduling.k8s.io/v1", "kind": "PriorityClass", "metadata": map[string]any{"name": ns}, "value": priority, "globalDefault": false, "preemptionPolicy": "Never"}, map[string]any{"apiVersion": "kueue.x-k8s.io/v1beta2", "kind": "ClusterQueue", "metadata": map[string]any{"name": ns}, "spec": map[string]any{"cohortName": name, "namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": ns}}, "queueingStrategy": "BestEffortFIFO", "fairSharing": map[string]any{"weight": "1"}, "preemption": map[string]any{"withinClusterQueue": "LowerPriority", "reclaimWithinCohort": "LowerPriority"}, "resourceGroups": []any{map[string]any{"coveredResources": []any{"nvidia.com/gpu"}, "flavors": []any{map[string]any{"name": name, "resources": []any{map[string]any{"name": "nvidia.com/gpu", "nominalQuota": int64(1), "borrowingLimit": int64(1)}}}}}}}}, map[string]any{"apiVersion": "kueue.x-k8s.io/v1beta2", "kind": "LocalQueue", "metadata": map[string]any{"name": "cozyai", "namespace": ns}, "spec": map[string]any{"clusterQueue": ns}}, map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": "callback", "namespace": ns}, "stringData": map[string]any{"SIGNING_KEY": signing, "WEBHOOK": url}})
	}
	// Credentials travel over stdin and remain only in namespaced Secret objects.
	raw, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": objects})

	t.Cleanup(func() {
		for _, ns := range []string{a, b} {
			for _, kind := range []string{"namespace", "clusterqueue", "priorityclass"} {
				if _, err := cp("aicust1", nil, "delete", kind, ns, "--ignore-not-found", "--wait=false"); err != nil {
					t.Error("queue fixture cleanup failed")
				}
			}
		}
		for _, kind := range []string{"cohort", "resourceflavor"} {
			if _, err := cp("aicust1", nil, "delete", kind, name, "--ignore-not-found", "--wait=false"); err != nil {
				t.Error("cohort cleanup failed")
			}
		}
	})
	if _, err = cp("aicust1", raw, "apply", "--validate=false", "-f", "-"); err != nil {
		t.Fatal("Kueue fixture creation failed")
	}
	submit := func(ns, id string) {
		obj := map[string]any{"apiVersion": "batch/v1", "kind": "Job", "metadata": map[string]any{"name": id, "namespace": ns, "labels": map[string]any{"kueue.x-k8s.io/queue-name": "cozyai", "ai.aenix.io/capacity-class": "interruptible"}}, "spec": map[string]any{"suspend": true, "backoffLimit": int64(1), "activeDeadlineSeconds": int64(900), "template": map[string]any{"spec": map[string]any{"automountServiceAccountToken": false, "priorityClassName": ns, "terminationGracePeriodSeconds": int64(30), "restartPolicy": "Never", "containers": []any{map[string]any{"name": "handler", "image": "python:3.12-slim", "command": []any{"python", "-c", preemptionHandler}, "envFrom": []any{map[string]any{"secretRef": map[string]any{"name": "callback"}}}, "env": []any{map[string]any{"name": "JOB_ID", "value": id}}, "resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "32Mi", "nvidia.com/gpu": "1"}, "limits": map[string]any{"cpu": "100m", "memory": "64Mi", "nvidia.com/gpu": "1"}}}}}}}}
		raw, _ := json.Marshal(obj)
		if _, err := cp("aicust1", raw, "apply", "--validate=false", "-f", "-"); err != nil {
			t.Fatal(err)
		}
	}
	running := func(ns string) int {
		raw, err := cp("aicust1", nil, "-n", ns, "get", "pods", "-o", "json")
		if err != nil {
			t.Fatal(err)
		}
		var pods corev1.PodList
		if json.Unmarshal(raw, &pods) != nil {
			t.Fatal("invalid queued pod list")
		}
		count := 0
		for _, pod := range pods.Items {
			if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
				count++
			}
		}
		return count
	}
	submit(a, "low-1")
	submit(a, "low-2")
	poll(t, "queue A borrows idle quota", 3*time.Minute, func() bool { return running(a) == 2 })
	for _, job := range []string{"low-1", "low-2"} {
		poll(t, "preemption signal handler ready", time.Minute, func() bool {
			raw, err := cp("aicust1", nil, "-n", a, "logs", "job/"+job, "--tail=5")
			return err == nil && strings.Contains(string(raw), "HANDLER_READY")
		})
	}
	submit(b, "high-1")
	poll(t, "cohort shares one GPU per queue", 3*time.Minute, func() bool { return running(a) == 1 && running(b) == 1 })
	r.Measured["fairShareGPU"] = map[string]int{"queueA": 1, "queueB": 1}
	var notification webhookObservation
	poll(t, "SIGTERM callback from preempted handler", time.Minute, func() bool {
		for id, v := range observe() {
			if (id == "low-1" || id == "low-2") && v.Attempts >= 2 && v.ValidSignature {
				notification = v
				return true
			}
		}
		return false
	})
	for _, status := range notification.Statuses {
		if status != "SIGTERM" {
			t.Error("preemption callback did not observe SIGTERM")
		}
	}
	r.Measured["preemptedHandlerWebhook"] = notification
	r.Measured["webhookOrigin"] = "cooperative workload SIGTERM handler"
	raw, err = cp("aicust1", nil, "-n", a, "get", "workloads.kueue.x-k8s.io", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	var workloads map[string]any
	if json.Unmarshal(raw, &workloads) != nil {
		t.Fatal("invalid Kueue workload evidence")
	}
	r.Measured["queueWorkloads"] = workloads
	r.Status = "partial"
	r.Reason = "Kueue preemption measured; callback originated in the workload, platform preemption notification still unverified"
}
func init() { drivers["D7"] = kueueFairness }
