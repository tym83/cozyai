//go:build e2e

package e2e

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

//go:embed jobs/load.py
var loadScript string

type loadRequest struct {
	Status     int     `json:"status"`
	Tokens     int     `json:"tokens"`
	RetryAfter bool    `json:"retryAfter"`
	Chunks     int     `json:"chunks"`
	Complete   bool    `json:"complete"`
	Seconds    float64 `json:"seconds"`
	ErrorCode  string  `json:"errorCode"`
	JobID      string  `json:"jobID"`
}
type loadResult struct {
	Requests       []loadRequest `json:"requests"`
	ElapsedSeconds float64       `json:"elapsedSeconds"`
}

func pythonJob(t *testing.T, r *result, script string, config any, key string, deadline time.Duration, during ...func()) []byte {
	t.Helper()
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline+time.Minute)
	defer cancel()
	name := fmt.Sprintf("e2e-%s-%d", strings.ToLower(r.ID), time.Now().UnixNano())
	ns := "tenant-aiprov"
	payload, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, StringData: map[string]string{"API_KEY": key, "CONFIG": string(payload)}}
	if _, err = k.CoreV1().Secrets(ns).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		t.Fatal("create job credentials failed")
	}
	t.Cleanup(func() {
		c, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		foreground := metav1.DeletePropagationForeground
		for _, err := range []error{k.BatchV1().Jobs(ns).Delete(c, name, metav1.DeleteOptions{PropagationPolicy: &foreground}), k.CoreV1().Secrets(ns).Delete(c, name, metav1.DeleteOptions{}), k.CoreV1().ConfigMaps(ns).Delete(c, name, metav1.DeleteOptions{})} {
			if err != nil && !apierrors.IsNotFound(err) {
				t.Error("in-cluster Job fixture cleanup failed")
			}
		}
	})
	if _, err = k.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: map[string]string{"run.py": script}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	zero := int32(0)
	seconds := int64(deadline.Seconds())
	no := false
	ttl := int32(3600)
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"ai.aenix.io/e2e": r.ID}}, Spec: batchv1.JobSpec{BackoffLimit: &zero, ActiveDeadlineSeconds: &seconds, TTLSecondsAfterFinished: &ttl, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{AutomountServiceAccountToken: &no, RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "probe", Image: "python:3.12-slim", Command: []string{"python", "/probe/run.py"}, EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}}, VolumeMounts: []corev1.VolumeMount{{Name: "script", MountPath: "/probe", ReadOnly: true}}, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")}}}}, Volumes: []corev1.Volume{{Name: "script", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}}}}}}}
	if r.ID == "D2" {
		// Opt this scoped-token coordinator into the stand's existing API egress
		// policy; ordinary load Jobs retain their default tenant networking.
		job.Spec.Template.Labels = map[string]string{"policy.cozystack.io/allow-to-apiserver": "true"}
	}
	if _, err = k.BatchV1().Jobs(ns).Create(ctx, job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	called := len(during) == 0
	for {
		state, err := k.BatchV1().Jobs(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal("read load Job failed")
		}
		if !called {
			running, err := k.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + name})
			if err == nil {
				for _, pod := range running.Items {
					if pod.Status.Phase == corev1.PodRunning {
						for _, f := range during {
							f()
						}
						called = true
						break
					}
				}
			}
		}
		if state.Status.Succeeded > 0 || state.Status.Failed > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("load Job deadline exceeded")
		case <-time.After(2 * time.Second):
		}
	}
	if !called {
		t.Error("load completed before concurrent action could execute")
	}
	pods, err := k.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + name})
	if err != nil || len(pods.Items) != 1 {
		t.Fatal("load Job must have exactly one pod")
	}
	pod := pods.Items[0]
	limit := int64(4 << 20)
	raw, err := k.CoreV1().Pods(ns).GetLogs(pod.Name, &corev1.PodLogOptions{Container: "probe", LimitBytes: &limit}).DoRaw(ctx)
	if err != nil {
		t.Fatal("cannot collect load results")
	}
	r.Measured["job"] = ns + "/" + name
	r.Measured["jobPodUID"] = string(pod.UID)
	if pod.Status.Phase != corev1.PodSucceeded {
		for _, status := range pod.Status.ContainerStatuses {
			if terminated := status.State.Terminated; terminated != nil {
				r.Measured["jobExitCode"] = terminated.ExitCode
				if r.ID == "D2" {
					var diagnostic struct {
						Cluster, Method, Exception string
						Status                     int
					}
					if json.Unmarshal([]byte(terminated.Message), &diagnostic) == nil {
						r.Measured["chaosAPIFailure"] = diagnostic
					}
				}
			}
		}
		t.Fatal("in-cluster Job failed; sanitized exit diagnostics recorded")
	}
	r.Evidence = append(r.Evidence, fmt.Sprintf("Job %s/%s Pod UID %s", ns, name, pod.UID))
	if len(pod.Status.ContainerStatuses) > 0 {
		r.Measured["jobImageID"] = pod.Status.ContainerStatuses[0].ImageID
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "COZYAI_RESULT=") {
			return []byte(strings.TrimPrefix(line, "COZYAI_RESULT="))
		}
	}
	t.Fatal("Job failed without a structured result; credentials and raw logs redacted")
	return nil
}

func loadJob(t *testing.T, r *result, key, model string, n, concurrency int, simultaneous bool, during ...func()) loadResult {
	config := map[string]any{"url": publicBase + "/v1/chat/completions", "requests": n, "concurrency": concurrency, "simultaneous": simultaneous, "timeout": 135, "body": map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "Say hello."}}, "max_tokens": 16, "stream": true, "stream_options": map[string]any{"include_usage": true}}}
	raw := pythonJob(t, r, loadScript, config, key, 25*time.Minute, during...)
	var out loadResult
	if json.Unmarshal(raw, &out) != nil || len(out.Requests) != n {
		t.Fatal("invalid load result count")
	}
	r.Measured["load"] = out
	return out
}
