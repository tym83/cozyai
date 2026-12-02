// Package sandboxapi exposes authenticated claims, exec and files over the
// workload Kubernetes API. Session state is stored on SandboxClaim objects.
package sandboxapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	sb "github.com/tym83/cozyai/internal/sandbox"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Server struct {
	Management client.Client
	Resolver   workload.ClusterResolver
	Auth       Authenticator
	Admitter   core.Admitter
	Executor   Executor
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /internal/sandbox/admission/{tenant}/{token}", s.admitPod)
	m.HandleFunc("POST /v1/sandboxes", s.create)
	m.HandleFunc("GET /v1/sandboxes/{tenant}/{id}", s.session)
	m.HandleFunc("DELETE /v1/sandboxes/{tenant}/{id}", s.session)
	m.HandleFunc("POST /v1/sandboxes/{tenant}/{id}/exec", s.session)
	m.HandleFunc("PUT /v1/sandboxes/{tenant}/{id}/files", s.session)
	m.HandleFunc("GET /v1/sandboxes/{tenant}/{id}/files", s.session)
	return m
}
func fail(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return fmt.Errorf("expected one JSON object")
	}
	return nil
}
func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	tenant, err := s.Auth.Tenant(r.Context(), bearer(r), r.RemoteAddr)
	if err != nil {
		fail(w, 401, "invalid_api_key", "Invalid API key")
		return
	}
	var req struct {
		Pool string `json:"pool"`
	}
	if decode(w, r, &req) != nil || len(validation.IsDNS1123Subdomain(req.Pool)) != 0 {
		fail(w, 400, "invalid_request", "A valid pool name is required")
		return
	}
	var pool api.SandboxPool
	if err := s.Management.Get(r.Context(), client.ObjectKey{Namespace: tenant, Name: req.Pool}, &pool); err != nil {
		fail(w, 404, "pool_not_found", "Pool not found")
		return
	}
	if suspended, _ := core.Suspension(&pool, pool.Spec.Suspended); suspended || pool.DeletionTimestamp != nil {
		fail(w, 409, "pool_suspended", "Pool is suspended or deleting")
		return
	}
	cond := meta.FindStatusCondition(pool.Status.Conditions, api.ConditionReady)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != pool.Generation {
		fail(w, 503, "pool_not_ready", "Pool isolation and template are not ready")
		return
	}
	cpu, mem := sb.Resources(&pool)
	if cpu == 0 {
		cpu = 1000
	}
	if mem == 0 {
		mem = 2 << 30
	}
	if s.Admitter == nil {
		fail(w, 503, "admission_unavailable", "Meter admission unavailable")
		return
	}
	a, err := s.Admitter.Admit(r.Context(), core.AdmissionRequest{Tenant: tenant, Product: "sandbox", CapacityClass: "on-demand", CPUMillis: cpu, MemoryBytes: mem})
	if err != nil {
		fail(w, 503, "admission_unavailable", "Meter admission unavailable")
		return
	}
	if !a.Allowed {
		fail(w, 402, "admission_denied", a.Reason)
		return
	}
	cl, err := s.Resolver.Resolve(r.Context(), tenant)
	if err != nil {
		fail(w, 503, "no_workload_cluster", "Workload cluster unavailable")
		return
	}
	id := "sb-" + random(16)
	token := "sbx-" + random(32)
	now := time.Now().UTC()
	idle, life := sb.Durations(&pool)
	claim := sb.Object("SandboxClaim", cl.TenantNamespace, id)
	claim.SetLabels(map[string]string{api.LabelManaged: "true", api.LabelTenant: tenant, api.LabelSandboxPool: pool.Name, sb.PoolUID: string(pool.UID)})
	claim.SetAnnotations(map[string]string{sb.TokenHash: sb.Hash(token), sb.LastActivity: now.Format(time.RFC3339Nano), sb.ExpiresAt: now.Add(life).Format(time.RFC3339), sb.IdleSeconds: strconv.FormatInt(int64(idle/time.Second), 10)})
	claim.Object["spec"] = map[string]any{"warmPoolRef": map[string]any{"name": sb.Name(&pool)}, "lifecycle": map[string]any{"shutdownTime": now.Add(life).Format(time.RFC3339), "shutdownPolicy": "Delete"}}
	if err := cl.Client.Create(r.Context(), claim, client.FieldOwner("cozyai-sandbox-api")); err != nil {
		fail(w, 503, "claim_failed", "Cannot claim sandbox; capacity may be exhausted")
		return
	}
	writeJSON(w, 202, map[string]any{"id": id, "tenant": tenant, "token": token, "url": "/v1/sandboxes/" + tenant + "/" + id, "expiresAt": now.Add(life).Format(time.RFC3339)})
}
func random(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	tenant, id := r.PathValue("tenant"), r.PathValue("id")
	if len(validation.IsDNS1123Label(tenant)) != 0 || len(validation.IsDNS1123Label(id)) != 0 {
		fail(w, 404, "sandbox_not_found", "Sandbox not found")
		return
	}
	cl, err := s.Resolver.Resolve(r.Context(), tenant)
	if err != nil {
		fail(w, 404, "sandbox_not_found", "Sandbox not found")
		return
	}
	claim := sb.Object("SandboxClaim", cl.TenantNamespace, id)
	if err := cl.Client.Get(r.Context(), client.ObjectKeyFromObject(claim), claim); err != nil {
		fail(w, 404, "sandbox_not_found", "Sandbox not found")
		return
	}
	token := bearer(r)
	hash := claim.GetAnnotations()[sb.TokenHash]
	valid := hash != "" && subtle.ConstantTimeCompare([]byte(hash), []byte(sb.Hash(token))) == 1
	if !valid && strings.HasPrefix(token, "sk-cozy-") {
		t, e := s.Auth.Tenant(r.Context(), token, r.RemoteAddr)
		valid = e == nil && t == tenant
	}
	if !valid {
		fail(w, 401, "invalid_sandbox_token", "Invalid sandbox token")
		return
	}
	if claim.GetLabels()[api.LabelTenant] != tenant || claim.GetLabels()[api.LabelManaged] != "true" {
		fail(w, 404, "sandbox_not_found", "Sandbox not found")
		return
	}
	if claim.GetAnnotations()[api.AnnotationManagedBy] == api.ManagedByGitOps && r.Method != http.MethodGet {
		fail(w, 409, "managed_by_gitops", fmt.Sprintf("SandboxClaim %s/%s is managed from Git; change it in the repository", claim.GetNamespace(), id))
		return
	}
	expiry, e1 := time.Parse(time.RFC3339, claim.GetAnnotations()[sb.ExpiresAt])
	last, e2 := time.Parse(time.RFC3339Nano, claim.GetAnnotations()[sb.LastActivity])
	idle, e3 := strconv.ParseInt(claim.GetAnnotations()[sb.IdleSeconds], 10, 64)
	if claim.GetDeletionTimestamp() != nil || e1 != nil || e2 != nil || e3 != nil || time.Now().After(expiry) || time.Since(last) > time.Duration(idle)*time.Second {
		fail(w, 410, "sandbox_expired", "Sandbox expired")
		return
	}
	var pool api.SandboxPool
	if err := s.Management.Get(r.Context(), client.ObjectKey{Namespace: tenant, Name: claim.GetLabels()[api.LabelSandboxPool]}, &pool); err != nil || string(pool.UID) != claim.GetLabels()[sb.PoolUID] {
		fail(w, 410, "pool_deleted", "Pool no longer exists")
		return
	}
	if suspended, _ := core.Suspension(&pool, pool.Spec.Suspended); suspended || pool.DeletionTimestamp != nil {
		fail(w, 409, "pool_suspended", "Pool is suspended or deleting")
		return
	}
	if r.Method == http.MethodDelete {
		if err := cl.Client.Delete(r.Context(), claim); err != nil {
			fail(w, 503, "delete_failed", "Delete failed")
			return
		}
		w.WriteHeader(204)
		return
	}
	// Optimistic resourceVersion prevents lost last-activity updates and races
	// against deletion. Tokens themselves never enter a pod or an exec command.
	if claim.GetAnnotations()[api.AnnotationManagedBy] != api.ManagedByGitOps {
		before := claim.DeepCopy()
		annotations := claim.GetAnnotations()
		annotations[sb.LastActivity] = time.Now().UTC().Format(time.RFC3339Nano)
		claim.SetAnnotations(annotations)
		if err := cl.Client.Patch(r.Context(), claim, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			fail(w, 409, "session_changed", "Retry the request")
			return
		}
	}
	pod, err := sessionPod(r.Context(), cl.Client, claim)
	if err != nil {
		fail(w, 503, "sandbox_pending", "Sandbox is not ready; retry shortly")
		return
	}
	if r.Method == http.MethodGet && !strings.HasSuffix(r.URL.Path, "/files") {
		writeJSON(w, 200, map[string]string{"id": id, "state": "Ready"})
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), minTime(expiry, time.Now().Add(5*time.Minute)))
	defer cancel()
	if claim.GetAnnotations()[api.AnnotationManagedBy] != api.ManagedByGitOps {
		go keepActive(ctx, cl.Client, client.ObjectKeyFromObject(claim), time.Duration(idle)*time.Second)
	}
	if strings.HasSuffix(r.URL.Path, "/exec") {
		var req struct {
			Command []string `json:"command"`
		}
		if decode(w, r, &req) != nil || len(req.Command) == 0 || len(req.Command) > 128 {
			fail(w, 400, "invalid_command", "command must be a nonempty argv array")
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(200)
		stream := &streamWriter{w: w}
		err := s.Executor.Exec(ctx, cl.Config, cl.TenantNamespace, pod, req.Command, nil, channelWriter{stream, "stdout"}, channelWriter{stream, "stderr"})
		result := map[string]any{"type": "exit", "code": 0}
		if err != nil {
			result["code"] = 1
			var exit interface{ ExitStatus() int }
			if errors.As(err, &exit) {
				result["code"] = exit.ExitStatus()
			}
			result["error"] = "execution failed"
		}
		stream.send(result)
		return
	}
	name := r.URL.Query().Get("path")
	if !strings.HasPrefix(name, "/workspace/") || path.Clean(name) != name || strings.ContainsRune(name, 0) {
		fail(w, 400, "invalid_path", "path must be a canonical path under /workspace")
		return
	}
	// Pass the path as argv, never interpolate it into shell source. Symlinks
	// cannot cross the container boundary; no host or credential mounts exist.
	if r.Method == http.MethodPut {
		body := http.MaxBytesReader(w, r.Body, 8<<20)
		err := s.Executor.Exec(ctx, cl.Config, cl.TenantNamespace, pod, []string{"sh", "-c", "cat > \"$1\"", "write-file", name}, body, io.Discard, io.Discard)
		if err != nil {
			fail(w, 502, "file_write_failed", "File write failed")
			return
		}
		w.WriteHeader(204)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Add("Trailer", "X-Sandbox-Error")
	if err := s.Executor.Exec(ctx, cl.Config, cl.TenantNamespace, pod, []string{"cat", "--", name}, nil, flushWriter{w}, io.Discard); err != nil {
		w.Header().Set("X-Sandbox-Error", "file_read_failed")
	}
}
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
func sessionPod(ctx context.Context, c client.Client, claim *unstructured.Unstructured) (string, error) {
	name, _, _ := unstructured.NestedString(claim.Object, "status", "sandbox", "name")
	if name == "" {
		return "", fmt.Errorf("pending claim")
	}
	sandbox := sb.Object("Sandbox", claim.GetNamespace(), name)
	if err := c.Get(ctx, client.ObjectKeyFromObject(sandbox), sandbox); err != nil {
		return "", err
	}
	owned := false
	for _, owner := range sandbox.GetOwnerReferences() {
		if owner.Kind == "SandboxClaim" && owner.UID == claim.GetUID() {
			owned = true
		}
	}
	if !owned {
		return "", fmt.Errorf("sandbox is not owned by this claim")
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(claim.GetNamespace()), client.MatchingLabels{sb.PoolUID: claim.GetLabels()[sb.PoolUID]}); err != nil {
		return "", err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		for _, owner := range p.OwnerReferences {
			if owner.UID == sandbox.GetUID() && owner.Kind == "Sandbox" && p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning {
				ready := false
				for _, cond := range p.Status.Conditions {
					if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
						ready = true
					}
				}
				if !ready {
					continue
				}
				return p.Name, nil
			}
		}
	}
	return "", fmt.Errorf("pending pod")
}

type streamWriter struct {
	mu sync.Mutex
	w  http.ResponseWriter
}

func (s *streamWriter) send(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = json.NewEncoder(s.w).Encode(v)
	_ = http.NewResponseController(s.w).Flush()
}

type channelWriter struct {
	s       *streamWriter
	channel string
}

func (w channelWriter) Write(p []byte) (int, error) {
	w.s.send(map[string]string{"type": w.channel, "data": string(p)})
	return len(p), nil
}

type flushWriter struct{ http.ResponseWriter }

func (w flushWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	_ = http.NewResponseController(w.ResponseWriter).Flush()
	return n, err
}

// keepActive prevents idle collection while an exec/file stream is in flight.
// Absolute expiry is never extended, and optimistic updates cannot resurrect a
// deleted claim. A failed update is retried on the next tick.
func keepActive(ctx context.Context, c client.Client, key client.ObjectKey, idle time.Duration) {
	interval := min(30*time.Second, max(time.Second, idle/3))
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			claim := sb.Object("SandboxClaim", key.Namespace, key.Name)
			if err := c.Get(ctx, key, claim); err != nil {
				return
			}
			if claim.GetDeletionTimestamp() != nil {
				return
			}
			before := claim.DeepCopy()
			a := claim.GetAnnotations()
			a[sb.LastActivity] = time.Now().UTC().Format(time.RFC3339Nano)
			claim.SetAnnotations(a)
			_ = c.Patch(ctx, claim, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		}
	}
}
