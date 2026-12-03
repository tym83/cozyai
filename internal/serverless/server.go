// Package serverless serves the RunPod client and worker protocols. Persistent
// state is owned by store.Jobs; HTTP replicas are interchangeable.
package serverless

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/tym83/cozyai/internal/identity"
	"github.com/tym83/cozyai/internal/keymaterial"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tym83/cozyai/internal/store"
)

type Server struct {
	Corporate      *identity.Requests
	TrustedProxies []netip.Prefix
	Jobs           store.Jobs
	Auth           Authenticator
	InternalAuth   func(*http.Request) bool
	Blobs          Blobs
	WorkerSecret   []byte
	WebhookSecret  []byte
	WebhookClient  *http.Client
	Lease          time.Duration
	Poll           time.Duration
	QueueLimit     int
}

func New(j store.Jobs, a Authenticator) *Server {
	return &Server{Jobs: j, Auth: a, Lease: 60 * time.Second, Poll: 200 * time.Millisecond, QueueLimit: 10000}
}
func (s *Server) Public() http.Handler {
	m := http.NewServeMux()
	for _, p := range []string{"POST /v2/{endpoint}/run", "POST /v2/{endpoint}/runsync", "GET /v2/{endpoint}/status/{job}", "GET /v2/{endpoint}/stream/{job}", "POST /v2/{endpoint}/cancel/{job}", "POST /v2/{endpoint}/retry/{job}", "GET /v2/{endpoint}/health", "POST /v2/{endpoint}/purge-queue"} {
		m.HandleFunc(p, s.client)
	}
	for _, p := range []string{"GET /v2/{endpoint}/job-take/{worker}", "GET /v2/{endpoint}/job-take-batch/{worker}", "GET /v2/{endpoint}/job-stop/{worker}", "GET /v2/{endpoint}/ping/{worker}", "POST /v2/{endpoint}/job-done/{worker}/{job}", "POST /v2/{endpoint}/job-stream/{worker}/{job}"} {
		m.HandleFunc(p, s.worker)
	}
	return m
}
func write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": strings.ReplaceAll(code, "_", " ")}})
}
func storeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail(w, 404, "not_found")
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrLeaseLost):
		fail(w, 409, "conflict")
	case errors.Is(err, store.ErrQueueFull):
		w.Header().Set("Retry-After", "1")
		fail(w, 429, "queue_full")
	default:
		slog.Error("serverless storage operation failed", "error", err)
		fail(w, 503, "storage_unavailable")
	}
}
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 20<<20)
	d := json.NewDecoder(r.Body)
	if err := d.Decode(v); err != nil {
		fail(w, 400, "invalid_json")
		return false
	}
	if err := d.Decode(new(any)); err != io.EOF {
		fail(w, 400, "invalid_json")
		return false
	}
	return true
}
func (s *Server) load(ctx context.Context, b []byte, ref string) (json.RawMessage, error) {
	if ref != "" {
		if s.Blobs == nil {
			return nil, errors.New("blob storage unavailable")
		}
		v, e := s.Blobs.Get(ctx, ref)
		return v, e
	}
	return b, nil
}
func (s *Server) spill(ctx context.Context, ep string, b []byte) ([]byte, string, error) {
	if len(b) <= store.InlineLimit {
		return b, "", nil
	}
	if s.Blobs == nil {
		return nil, "", errors.New("blob storage unavailable")
	}
	ref := ep + "/" + uuid.NewString()
	err := s.Blobs.Put(ctx, ref, b)
	return nil, ref, err
}
func (s *Server) cleanup(ctx context.Context, refs []string) {
	if s.Blobs != nil {
		for _, r := range refs {
			if r != "" {
				if err := s.Blobs.Delete(ctx, r); err != nil {
					slog.Error("blob cleanup failed; bucket lifecycle will reclaim", "error", err)
				}
			}
		}
	}
}

func (s *Server) response(ctx context.Context, j store.Job) (map[string]any, error) {
	v := map[string]any{"id": j.ID, "status": j.State}
	if j.StartedAt != nil {
		v["delayTime"] = max(int64(0), j.StartedAt.Sub(j.CreatedAt).Milliseconds())
	}
	if j.CompletedAt != nil && j.StartedAt != nil {
		v["executionTime"] = max(int64(0), j.CompletedAt.Sub(*j.StartedAt).Milliseconds())
	}
	if j.WorkerID != "" {
		v["workerId"] = j.WorkerID
	}
	if j.Error != "" {
		v["error"] = j.Error
	}
	if len(j.Output) > 0 || j.OutputRef != "" {
		b, err := s.load(ctx, j.Output, j.OutputRef)
		if err != nil {
			return nil, err
		}
		v["output"] = b
	}
	return v, nil
}
func (s *Server) sendJob(w http.ResponseWriter, r *http.Request, j store.Job) {
	v, err := s.response(r.Context(), j)
	if err != nil {
		storeError(w, err)
		return
	}
	write(w, v)
}
func (s *Server) client(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	epID := r.PathValue("endpoint")
	if s.Auth == nil {
		fail(w, 401, "invalid_api_key")
		return
	}
	key, err := s.Auth.Authenticate(ctx, bearer(r), keymaterial.ClientAddress(r, s.TrustedProxies))
	if err != nil && s.Corporate != nil && !strings.HasPrefix(bearer(r), keymaterial.KeyPrefix) {
		var u identity.User
		u, err = s.Corporate.Authenticate(r)
		if err == nil {
			key, err = identity.Key(u, r.Header.Get("X-Tenant"))
		}
	}
	if err != nil {
		fail(w, 401, "invalid_api_key")
		return
	}
	ep, err := s.Jobs.GetEndpoint(ctx, epID)
	if err != nil {
		storeError(w, err)
		return
	}
	if !keymaterial.Visible(key, ep.Tenant) {
		fail(w, 404, "not_found")
		return
	}
	if !keymaterial.Allowed(key, epID) {
		fail(w, 403, "endpoint_not_allowed")
		return
	}
	op := strings.Split(r.URL.Path, "/")[3]
	id := r.PathValue("job")
	switch op {
	case "run", "runsync":
		s.submit(w, r, ep, op == "runsync")
	case "status":
		j, e := s.Jobs.Get(ctx, epID, id)
		if e != nil {
			storeError(w, e)
			return
		}
		s.sendJob(w, r, j)
	case "cancel":
		j, e := s.Jobs.Cancel(ctx, epID, id)
		if e != nil {
			storeError(w, e)
			return
		}
		s.sendJob(w, r, j)
	case "retry":
		if suspended(w, ep) {
			return
		}
		j, e := s.Jobs.Retry(ctx, epID, id)
		if e != nil {
			storeError(w, e)
			return
		}
		s.sendJob(w, r, j)
	case "stream":
		chunks, j, e := s.Jobs.ReadStream(ctx, epID, id, 100)
		if e != nil {
			storeError(w, e)
			return
		}
		out := []json.RawMessage{}
		for _, c := range chunks {
			out = append(out, json.RawMessage(c.Data))
		}
		write(w, map[string]any{"status": j.State, "stream": out})
	case "purge-queue":
		n, refs, e := s.Jobs.Purge(ctx, epID)
		if e != nil {
			storeError(w, e)
			return
		}
		s.cleanup(ctx, refs)
		write(w, map[string]any{"removed": n, "status": "success"})
	case "health":
		q, e := s.Jobs.QueueStats(ctx, epID, 2*s.Lease, 20*time.Second)
		if e != nil {
			storeError(w, e)
			return
		}
		busy := 0
		for _, a := range q.Workers {
			if a.Busy {
				busy++
			}
		}
		write(w, map[string]any{"jobs": map[string]int64{"inQueue": q.InQueue, "inProgress": q.InProgress, "completed": q.Completed, "failed": q.Failed, "cancelled": q.Cancelled, "timedOut": q.TimedOut, "retried": q.Retried}, "workers": map[string]int{"idle": len(q.Workers) - busy, "running": busy, "ready": len(q.Workers), "initializing": 0, "throttled": 0}})
	}
}
func suspended(w http.ResponseWriter, e store.ServerlessEndpoint) bool {
	switch e.Suspended {
	case store.SuspendedByUser:
		fail(w, 409, "endpoint_suspended")
		return true
	case store.SuspendedByUsage:
		fail(w, 402, "insufficient_balance")
		return true
	}
	return false
}
func (s *Server) submit(w http.ResponseWriter, r *http.Request, ep store.ServerlessEndpoint, sync bool) {
	if suspended(w, ep) {
		return
	}
	var req struct {
		Input   json.RawMessage `json:"input"`
		Webhook string          `json:"webhook"`
		Policy  struct {
			ExecutionTimeout int64 `json:"executionTimeout"`
			TTL              int64 `json:"ttl"`
			LowPriority      bool  `json:"lowPriority"`
		} `json:"policy"`
	}
	if !decode(w, r, &req) {
		return
	}
	if len(req.Input) == 0 || string(req.Input) == "null" {
		fail(w, 400, "input_required")
		return
	}
	if req.Webhook != "" {
		if len(s.WebhookSecret) < 32 || !validWebhook(req.Webhook) {
			fail(w, 400, "invalid_webhook")
			return
		}
	}
	timeout := ep.ExecutionTimeout
	if req.Policy.ExecutionTimeout != 0 {
		if req.Policy.ExecutionTimeout < 5000 || req.Policy.ExecutionTimeout > 604800000 {
			fail(w, 400, "invalid_execution_timeout")
			return
		}
		timeout = time.Duration(req.Policy.ExecutionTimeout) * time.Millisecond
	}
	ttl := req.Policy.TTL
	if ttl == 0 {
		ttl = 86400000
	}
	if ttl < 10000 || ttl > 604800000 {
		fail(w, 400, "invalid_ttl")
		return
	}
	deadline := time.Now().Add(time.Duration(ttl) * time.Millisecond)
	resultTTL := ep.ResultTTL
	if sync {
		resultTTL = min(resultTTL, time.Minute)
	}
	j := store.Job{ID: uuid.NewString(), EndpointID: ep.ID, Tenant: ep.Tenant, State: store.JobInQueue, MaxAttempts: ep.MaxAttempts, ExecutionTimeout: timeout, TTL: resultTTL, QueueDeadline: &deadline, LowPriority: req.Policy.LowPriority, WebhookURL: req.Webhook}
	var err error
	j.Input, j.InputRef, err = s.spill(r.Context(), ep.ID, req.Input)
	if err != nil {
		storeError(w, err)
		return
	}
	limit := ep.QueueLimit
	if limit == 0 {
		limit = s.QueueLimit
	}
	if err = s.Jobs.Enqueue(r.Context(), j, limit); err != nil {
		s.cleanup(r.Context(), []string{j.InputRef})
		storeError(w, err)
		return
	}
	if sync {
		wait := 90 * time.Second
		if n, e := strconv.Atoi(r.URL.Query().Get("wait")); e == nil && n >= 1000 && n <= 570000 {
			wait = time.Duration(n) * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(r.Context(), wait)
		defer cancel()
		for {
			cur, e := s.Jobs.Get(r.Context(), ep.ID, j.ID)
			if e != nil {
				storeError(w, e)
				return
			}
			j = cur
			if j.State.Terminal() || !pause(ctx, s.Poll) {
				break
			}
		}
	}
	s.sendJob(w, r, j)
}
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
