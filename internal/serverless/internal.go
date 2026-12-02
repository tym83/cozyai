package serverless

import (
	"net/http"
	"regexp"
	"time"

	"github.com/tym83/cozyai/internal/store"
)

var endpointPattern = regexp.MustCompile(`^[a-z0-9]{14}$`)

func (s *Server) Internal() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("PUT /internal/v1/endpoints/{endpoint}", s.register)
	m.HandleFunc("DELETE /internal/v1/endpoints/{endpoint}", func(w http.ResponseWriter, r *http.Request) {
		refs, err := s.Jobs.DeleteEndpoint(r.Context(), r.PathValue("endpoint"))
		if err != nil {
			storeError(w, err)
			return
		}
		s.cleanup(r.Context(), refs)
		w.WriteHeader(204)
	})
	m.HandleFunc("GET /internal/v1/endpoints/{endpoint}/queue", func(w http.ResponseWriter, r *http.Request) {
		q, err := s.Jobs.QueueStats(r.Context(), r.PathValue("endpoint"), 2*s.Lease, 20*time.Second)
		if err != nil {
			storeError(w, err)
			return
		}
		busy := []string{}
		stop := []string{}
		for _, a := range q.Workers {
			if a.Busy {
				busy = append(busy, a.ID)
			}
			if a.Stuck || (a.RefreshRequested && !a.Busy) {
				stop = append(stop, a.ID)
			}
		}
		write(w, map[string]any{"inQueue": q.InQueue, "inProgress": q.InProgress, "scalingQueue": q.ScalingQueue, "busyWorkers": busy, "stopWorkers": stop, "oldestQueuedAt": q.OldestQueuedAt, "workers": q.Workers})
	})
	m.HandleFunc("POST /internal/v1/endpoints/{endpoint}/workers/{worker}/drain", func(w http.ResponseWriter, r *http.Request) {
		ok, err := s.Jobs.DrainWorker(r.Context(), r.PathValue("endpoint"), r.PathValue("worker"))
		if err != nil {
			storeError(w, err)
			return
		}
		if !ok {
			fail(w, 409, "worker_busy")
			return
		}
		write(w, map[string]bool{"drained": true})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.InternalAuth == nil || !s.InternalAuth(r) {
			fail(w, 403, "forbidden")
			return
		}
		m.ServeHTTP(w, r)
	})
}
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Tenant           string              `json:"tenant"`
		MaxAttempts      int                 `json:"maxAttempts"`
		ExecutionTimeout string              `json:"executionTimeout"`
		TTL              string              `json:"ttl"`
		Suspended        bool                `json:"suspended"`
		SuspendReason    store.SuspendReason `json:"suspendReason"`
		QueueLimit       int                 `json:"queueLimit"`
		WorkerToken      string              `json:"workerToken"`
	}
	if !decode(w, r, &req) {
		return
	}
	timeout, e1 := time.ParseDuration(req.ExecutionTimeout)
	ttl, e2 := time.ParseDuration(req.TTL)
	if !endpointPattern.MatchString(r.PathValue("endpoint")) || req.Tenant == "" || req.MaxAttempts < 1 || req.MaxAttempts > 10 || e1 != nil || e2 != nil || timeout <= 0 || ttl <= 0 || req.QueueLimit < 0 || len(req.WorkerToken) < 32 || len(s.WorkerSecret) < 32 {
		fail(w, 400, "invalid_endpoint")
		return
	}
	reason := req.SuspendReason
	if req.Suspended && reason == "" {
		reason = store.SuspendedByUser
	}
	if reason != "" && reason != store.SuspendedByUser && reason != store.SuspendedByUsage {
		fail(w, 400, "invalid_suspend_reason")
		return
	}
	e := store.ServerlessEndpoint{ID: r.PathValue("endpoint"), Tenant: req.Tenant, MaxAttempts: req.MaxAttempts, ExecutionTimeout: timeout, ResultTTL: ttl, QueueLimit: req.QueueLimit, Suspended: reason, WorkerTokenHMAC: Digest(s.WorkerSecret, req.WorkerToken)}
	if err := s.Jobs.UpsertEndpoint(r.Context(), e); err != nil {
		storeError(w, err)
		return
	}
	write(w, map[string]bool{"registered": true})
}
