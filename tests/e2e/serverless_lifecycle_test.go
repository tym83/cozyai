//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

func cancelRetry(t *testing.T, r *result) {
	f := serverlessFixture(t, "tenant-aicust1", "2.4.1", false, 0, 1)
	queued := f.submit(t, map[string]any{"echo": "queued"}, map[string]any{"policy": map[string]any{"lowPriority": true}})
	f.state(t, queued, "IN_QUEUE", 10*time.Second)
	v := f.call(t, "POST", "/cancel/"+queued, nil)
	if v["status"] != "CANCELLED" {
		t.Error("queued cancel failed")
	}
	applicationID := fmt.Sprintf("cancel-%d", time.Now().UnixNano())
	running := f.submit(t, map[string]any{"applicationID": applicationID, "sleep": 120}, nil)
	v = f.state(t, running, "IN_PROGRESS", 3*time.Minute)
	worker, _ := v["workerId"].(string)
	if worker == "" {
		t.Fatal("missing running worker identity")
	}
	marker := fmt.Sprintf("/tmp/running-%x", sha256.Sum256([]byte(applicationID)))
	heartbeat := func() (float64, bool) {
		_, err := f.kube.CoreV1().Pods(f.namespace).Get(context.Background(), worker, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return -1, true
		}
		if err != nil {
			return 0, false
		}
		script := "import os,time; p='" + marker + "'; print(time.time()-os.stat(p).st_mtime if os.path.exists(p) else -1)"
		raw, err := cp(strings.TrimPrefix(f.tenant, "tenant-"), nil, "-n", f.namespace, "exec", worker, "--", "python", "-c", script)
		if err != nil {
			return 0, false
		}
		age, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
		return age, err == nil
	}
	poll(t, "handler heartbeat positive control", 20*time.Second, func() bool { age, ok := heartbeat(); return ok && age >= 0 && age < 2 })
	started := time.Now()
	v = f.call(t, "POST", "/cancel/"+running, nil)
	if v["status"] != "CANCELLED" {
		t.Error("running cancel failed")
	}
	poll(t, "handler actually stops", 30*time.Second, func() bool { age, ok := heartbeat(); return ok && (age < 0 || age > 2) })
	delay := time.Since(started).Seconds()
	r.Measured["handlerStopSeconds"] = delay
	if delay > 30 {
		t.Errorf("handler stop took %.3fs", delay)
	}
	f.state(t, running, "CANCELLED", 5*time.Second)
	// Keep one worker so failOnce's state survives the retry; the handler is unchanged.
	_, err := f.api.Patch(context.Background(), f.name, types.MergePatchType, []byte(`{"spec":{"scaling":{"minWorkers":1,"maxWorkers":1,"idleTimeout":"5s"}}}`), metav1.PatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	failed := f.submit(t, map[string]any{"failOnce": true, "applicationID": fmt.Sprintf("retry-%d", time.Now().UnixNano())}, nil)
	f.state(t, failed, "FAILED", 3*time.Minute)
	f.call(t, "POST", "/retry/"+failed, nil)
	f.state(t, failed, "COMPLETED", 2*time.Minute)
	r.Measured["queuedCancelled"] = true
	r.Measured["retryCompleted"] = true
}

func leaseRecovery(t *testing.T, r *result) {
	f := serverlessFixture(t, "tenant-aicust1", "2.4.1", false, 0, 1)
	id := f.submit(t, map[string]any{"sleep": 20}, nil)
	v := f.state(t, id, "IN_PROGRESS", 3*time.Minute)
	worker, _ := v["workerId"].(string)
	if worker == "" {
		t.Fatal("worker identity missing")
	}
	zero := int64(0)
	if err := f.kube.CoreV1().Pods(f.namespace).Delete(context.Background(), worker, metav1.DeleteOptions{GracePeriodSeconds: &zero}); err != nil {
		t.Fatal(err)
	}
	f.state(t, id, "COMPLETED", 5*time.Minute)
	db := usageDB(t)
	var attempts, completed int
	if err := db.QueryRow(context.Background(), "SELECT max(attempts),count(*) FILTER (WHERE state='COMPLETED') FROM serverless_jobs WHERE tenant=$1 AND endpoint_id=$2 AND id=$3", "tenant-aicust1", f.id, id).Scan(&attempts, &completed); err != nil {
		t.Fatal("lease history unavailable")
	}
	r.Measured["attempts"] = attempts
	r.Measured["completedRecords"] = completed
	if attempts < 2 || completed != 1 {
		t.Errorf("attempts=%d completed=%d", attempts, completed)
	}
}

func busyWorkerDrain(t *testing.T, r *result) {
	f := serverlessFixture(t, "tenant-aicust1", "2.4.1", false, 0, 2)
	busy := f.submit(t, map[string]any{"sleep": 30}, nil)
	fast := f.submit(t, map[string]any{"echo": "quick"}, nil)
	v := f.state(t, busy, "IN_PROGRESS", 3*time.Minute)
	worker, _ := v["workerId"].(string)
	pod, err := f.kube.CoreV1().Pods(f.namespace).Get(context.Background(), worker, metav1.GetOptions{})
	if err != nil {
		t.Fatal("busy worker absent")
	}
	uid := pod.UID
	poll(t, "two workers before scale-down", time.Minute, func() bool { return len(f.pods(t)) == 2 })
	f.state(t, fast, "COMPLETED", time.Minute)
	idleRemoved := false
	observations := 0
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		v = f.call(t, "GET", "/status/"+busy, nil)
		if v["status"] == "COMPLETED" {
			break
		}
		pods := f.pods(t)
		found := false
		for _, p := range pods {
			if p.UID == uid && p.DeletionTimestamp == nil {
				found = true
			}
		}
		if !found {
			t.Fatal("scale-down removed a busy worker")
		}
		if len(pods) == 1 {
			idleRemoved = true
		}
		observations++
		time.Sleep(time.Second)
	}
	f.state(t, busy, "COMPLETED", time.Minute)
	r.Measured["busyObservations"] = observations
	r.Measured["idleRemovedWhileBusy"] = idleRemoved
	if !idleRemoved || observations == 0 {
		t.Error("busy/idle scale-down was not exercised")
	}
	poll(t, "workers scale to zero", time.Minute, func() bool { return len(f.pods(t)) == 0 })
}

func restartPersistence(t *testing.T, r *result) {
	f := serverlessFixture(t, "tenant-aicust1", "2.4.1", false, 0, 2)
	ids := []string{}
	for i := 0; i < 20; i++ {
		ids = append(ids, f.submit(t, map[string]any{"sleep": 2, "n": i}, nil))
	}
	f.state(t, ids[0], "IN_PROGRESS", 3*time.Minute)
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cozyai-serverless", "cozyai-controller"} {
		patch := []byte(fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"ai.aenix.io/e2e-restart":%q}}}}}`, time.Now().UTC().Format(time.RFC3339Nano)))
		if _, err := k.AppsV1().Deployments("cozy-ai").Patch(context.Background(), name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range ids {
		f.state(t, id, "COMPLETED", 5*time.Minute)
	}
	db := usageDB(t)
	var completed, distinct int
	if err := db.QueryRow(context.Background(), "SELECT count(*),count(DISTINCT id) FROM serverless_jobs WHERE tenant=$1 AND endpoint_id=$2 AND state='COMPLETED'", "tenant-aicust1", f.id).Scan(&completed, &distinct); err != nil {
		t.Fatal("completion evidence unavailable")
	}
	r.Measured["submitted"] = len(ids)
	r.Measured["completed"] = completed
	r.Measured["distinctCompleted"] = distinct
	if completed != len(ids) || distinct != len(ids) {
		t.Error("restart lost or duplicated jobs")
	}
}

func init() {
	drivers["B2"] = cancelRetry
	drivers["B3"] = leaseRecovery
	drivers["B4"] = busyWorkerDrain
	drivers["B5"] = restartPersistence
}
