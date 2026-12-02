package serverless

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/store"
)

func (s *Server) worker(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ep := r.PathValue("endpoint")
	worker := r.PathValue("worker")
	id := r.PathValue("job")
	e, err := s.Jobs.GetEndpoint(ctx, ep)
	if err != nil {
		storeError(w, err)
		return
	}
	if len(s.WorkerSecret) < 32 || !hmac.Equal(e.WorkerTokenHMAC, Digest(s.WorkerSecret, bearer(r))) {
		fail(w, 401, "invalid_worker_token")
		return
	}
	if len(worker) > 253 || worker == "" {
		fail(w, 400, "invalid_worker")
		return
	}
	op := strings.Split(r.URL.Path, "/")[3]
	switch op {
	case "job-take", "job-take-batch":
		n := 1
		if op == "job-take-batch" {
			n, _ = strconv.Atoi(r.URL.Query().Get("batch_size"))
			n = max(1, min(n, 64))
		}
		poll, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for {
			jobs, err := s.Jobs.Lease(ctx, ep, worker, n, s.Lease)
			if err != nil {
				storeError(w, err)
				return
			}
			if len(jobs) > 0 {
				out := []map[string]any{}
				for _, j := range jobs {
					input, err := s.load(ctx, j.Input, j.InputRef)
					if err != nil {
						storeError(w, err)
						return
					}
					out = append(out, map[string]any{"id": j.LeaseToken, "input": input})
				}
				if op == "job-take" {
					write(w, out[0])
				} else {
					write(w, out)
				}
				return
			}
			if !pause(poll, s.Poll) {
				w.WriteHeader(204)
				return
			}
		}
	case "ping":
		raw := r.URL.Query()["job_id"]
		ids := []string{}
		for _, v := range raw {
			for _, id := range strings.Split(v, ",") {
				if id != "" {
					ids = append(ids, id)
				}
			}
		}
		stop, err := s.Jobs.Heartbeat(ctx, ep, worker, ids, r.URL.Query().Get("runpod_version"), s.Lease)
		if err != nil {
			storeError(w, err)
			return
		}
		if stop == nil {
			stop = []string{}
		}
		write(w, map[string]any{"jobsToStop": stop})
	case "job-stop":
		poll, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for {
			ids, err := s.Jobs.StopSignals(ctx, ep, worker)
			if err != nil {
				storeError(w, err)
				return
			}
			if len(ids) > 0 {
				write(w, map[string]any{"jobsToStop": ids})
				return
			}
			if !pause(poll, s.Poll) {
				w.WriteHeader(204)
				return
			}
		}
	case "job-done", "job-stream":
		job, err := s.Jobs.GetByLease(ctx, ep, worker, id)
		if err != nil {
			storeError(w, err)
			return
		}
		token := id
		id = job.ID
		var req struct {
			Output  json.RawMessage `json:"output"`
			Error   json.RawMessage `json:"error"`
			StopPod bool            `json:"stopPod"`
		}
		// The SDK labels this JSON as application/x-www-form-urlencoded.
		if !decode(w, r, &req) {
			return
		}
		if op == "job-stream" {
			if len(req.Output) > store.InlineLimit {
				fail(w, 413, "stream_chunk_too_large")
				return
			}
			data, _ := json.Marshal(map[string]any{"output": req.Output})
			if _, err := s.Jobs.AppendStream(ctx, ep, id, worker, data, s.Lease, token); err != nil {
				storeError(w, err)
				return
			}
		} else {
			result := store.JobResult{LeaseToken: token, State: store.JobCompleted, StopPod: req.StopPod}
			if len(req.Error) > 0 && string(req.Error) != "null" && string(req.Error) != `""` {
				result.State = store.JobFailed
				if json.Unmarshal(req.Error, &result.Error) != nil {
					result.Error = string(req.Error)
				}
			}
			result.Output, result.OutputRef, err = s.spill(ctx, ep, req.Output)
			if err != nil {
				storeError(w, err)
				return
			}
			if err = s.Jobs.Complete(ctx, ep, id, worker, result); err != nil {
				s.cleanup(ctx, []string{result.OutputRef})
				storeError(w, err)
				return
			}
		}
		write(w, map[string]bool{"ok": true})
	}
}
