//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type sdkConfig struct {
	Tenant             string `json:"tenant"`
	Namespace          string `json:"namespace"`
	EchoEndpoint       string `json:"echoEndpoint"`
	StreamEndpoint     string `json:"streamEndpoint"`
	EchoWorkerSecret   string `json:"echoWorkerSecret"`
	StreamWorkerSecret string `json:"streamWorkerSecret"`
	WorkerSecretKey    string `json:"workerSecretKey"`
	APIKeyFile         string `json:"apiKeyFile"`
}

func cp(tenant string, input []byte, args ...string) ([]byte, error) {
	if tenant != "aicust1" && tenant != "aicust2" {
		return nil, fmt.Errorf("ComputePlane outside allowlist")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join("..", "..", "stand", "cp-kubectl.sh"), append([]string{tenant}, args...)...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Env = append(os.Environ(), "MGMT_KUBECONFIG="+filepath.Join(os.Getenv("HOME"), "workshop.txt"), "MGMT_CONTEXT=admin@workshop")
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ComputePlane operation failed (output redacted)")
	}
	return b, nil
}
func runSDKCompatibility(t *testing.T, r *result) {
	path := os.Getenv("COZYAI_E2E_SDK_CONFIG")
	if path == "" {
		r.Status = "blocked"
		r.Reason = "COZYAI_E2E_SDK_CONFIG with controller-provisioned endpoints and worker secrets required"
		t.Skip(r.Reason)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("cannot read SDK fixture configuration")
	}
	var cfg sdkConfig
	if err = json.Unmarshal(b, &cfg); err != nil {
		t.Fatal("invalid SDK fixture configuration")
	}
	if (cfg.Tenant != "aicust1" && cfg.Tenant != "aicust2") || cfg.Namespace == "" || cfg.EchoEndpoint == "" || cfg.StreamEndpoint == "" || cfg.EchoEndpoint == cfg.StreamEndpoint || cfg.EchoWorkerSecret == "" || cfg.StreamWorkerSecret == "" || cfg.WorkerSecretKey == "" {
		t.Fatal("incomplete or unsafe SDK fixture configuration")
	}
	key, err := os.ReadFile(cfg.APIKeyFile)
	if err != nil {
		t.Fatal("cannot read client key file")
	}
	token := strings.TrimSpace(string(key))
	base := "https://ai.workshop.aenix.io"
	call := func(t *testing.T, endpoint, method, path string, body any) map[string]any {
		t.Helper()
		var input []byte
		if body != nil {
			input, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
		defer cancel()
		status, raw, err := exchange(ctx, base, "/v2/"+endpoint+path, method, token, bytes.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		if status != 200 {
			t.Fatalf("%s HTTP %d, want 200 (body redacted)", path, status)
		}
		var value map[string]any
		if json.Unmarshal(raw, &value) != nil {
			t.Fatal("invalid API JSON")
		}
		return value
	}
	for _, version := range []string{"2.2.1", "2.3.0", "2.4.1"} {
		t.Run(version, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				endpoint, secret := cfg.EchoEndpoint, cfg.EchoWorkerSecret
				if stream {
					endpoint, secret = cfg.StreamEndpoint, cfg.StreamWorkerSecret
				}
				name := fmt.Sprintf("e2e-sdk-%d", time.Now().UnixNano())
				env := []any{map[string]any{"name": "RUNPOD_ENDPOINT_ID", "value": endpoint}, map[string]any{"name": "RUNPOD_POD_ID", "value": name}, map[string]any{"name": "RUNPOD_AI_API_KEY", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": secret, "key": cfg.WorkerSecretKey}}}}
				for k, v := range map[string]string{"RUNPOD_WEBHOOK_GET_JOB": "/job-take/$ID?compat=1", "RUNPOD_WEBHOOK_POST_OUTPUT": "/job-done/$RUNPOD_POD_ID/$ID?compat=1", "RUNPOD_WEBHOOK_POST_STREAM": "/job-stream/$RUNPOD_POD_ID/$ID?compat=1", "RUNPOD_WEBHOOK_PING": "/ping/$RUNPOD_POD_ID?compat=1"} {
					env = append(env, map[string]any{"name": k, "value": base + "/v2/" + endpoint + v})
				}
				handler := "def handler(job):\n    return job['input']\n"
				if stream {
					handler = "async def handler(job):\n    for n in range(3):\n        yield {'n':n}\n"
				}
				script := "import runpod\n" + handler + "runpod.serverless.start({'handler':handler,'return_aggregate_stream':True})\n"
				pod := map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": name, "namespace": cfg.Namespace, "labels": map[string]string{"ai.aenix.io/e2e": "sdk"}}, "spec": map[string]any{"restartPolicy": "Never", "activeDeadlineSeconds": 600, "automountServiceAccountToken": false, "containers": []any{map[string]any{"name": "worker", "image": "python:3.12-slim", "env": env, "command": []string{"sh", "-ec", "pip install --no-cache-dir runpod==" + version + " >/dev/null && exec python -c \"$1\"", "worker", script}, "resources": map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "256Mi"}, "limits": map[string]string{"cpu": "1", "memory": "1Gi"}}}}}}
				data, _ := json.Marshal(pod)
				if _, err := cp(cfg.Tenant, data, "apply", "-f", "-"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if _, err := cp(cfg.Tenant, nil, "-n", cfg.Namespace, "delete", "pod", name, "--ignore-not-found", "--wait=false"); err != nil {
						t.Error(err)
					}
				})
				if _, err := cp(cfg.Tenant, nil, "-n", cfg.Namespace, "wait", "pod/"+name, "--for=condition=Ready", "--timeout=60s"); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(3 * time.Minute)
				for {
					health := call(t, endpoint, "GET", "/health", nil)
					workers, _ := health["workers"].(map[string]any)
					idle, _ := workers["idle"].(float64)
					ready, _ := workers["ready"].(float64)
					if idle+ready > 0 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("SDK worker did not register")
					}
					time.Sleep(time.Second)
				}
				payload := map[string]any{"input": map[string]any{"echo": "cozyai-e2e"}}
				job := call(t, endpoint, "POST", "/run", payload)
				id, ok := job["id"].(string)
				if !ok || id == "" {
					t.Fatal("missing job id")
				}
				deadline = time.Now().Add(2 * time.Minute)
				for {
					job = call(t, endpoint, "GET", "/status/"+id, nil)
					if job["status"] == "COMPLETED" {
						break
					}
					if job["status"] == "FAILED" || time.Now().After(deadline) {
						t.Fatal("job did not complete")
					}
					time.Sleep(time.Second)
				}
				if stream {
					chunks := call(t, endpoint, "GET", "/stream/"+id, nil)
					items, _ := chunks["stream"].([]any)
					if len(items) != 3 {
						t.Fatalf("got %d chunks, want 3", len(items))
					}
				} else {
					output, _ := job["output"].(map[string]any)
					if output["echo"] != "cozyai-e2e" {
						t.Fatal("echo output mismatch")
					}
					syncJob := call(t, endpoint, "POST", "/runsync?wait=90000", payload)
					if syncJob["status"] != "COMPLETED" {
						t.Fatal("runsync did not complete")
					}
				}
				r.Measured[version+fmt.Sprint("/stream=", stream)] = "completed"
				r.Evidence = append(r.Evidence, "ComputePlane "+cfg.Tenant+"/"+cfg.Namespace+"/"+name)
				if _, err := cp(cfg.Tenant, nil, "-n", cfg.Namespace, "delete", "pod", name, "--wait=true", "--timeout=30s"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
