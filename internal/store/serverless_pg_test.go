package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestServerlessPostgres(t *testing.T) {
	p := testPool(t)
	ctx := t.Context()
	if _, err := Migrate(ctx, p, 0); err != nil {
		t.Fatal(err)
	}
	q := NewPGJobs(p)
	ep := ServerlessEndpoint{ID: "testendpoint01", Tenant: "tenant-one", MaxAttempts: 3, ExecutionTimeout: time.Minute, ResultTTL: time.Hour}
	if err := q.UpsertEndpoint(ctx, ep); err != nil {
		t.Fatal(err)
	}
	enqueue := func() Job {
		t.Helper()
		j := Job{EndpointID: ep.ID, ID: uuid.NewString(), Tenant: ep.Tenant, Input: []byte(`{"hello":"world"}`), MaxAttempts: 3, ExecutionTimeout: time.Minute, TTL: time.Hour}
		if err := q.Enqueue(ctx, j, 1000); err != nil {
			t.Fatal(err)
		}
		return j
	}
	t.Run("concurrent claims and completion", func(t *testing.T) {
		for range 100 {
			enqueue()
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		seen := map[string]bool{}
		for n := range 20 {
			wg.Go(func() {
				worker := fmt.Sprintf("worker-%d", n)
				for {
					jobs, err := q.Lease(ctx, ep.ID, worker, 3, time.Minute)
					if err != nil {
						t.Error(err)
						return
					}
					if len(jobs) == 0 {
						return
					}
					for _, j := range jobs {
						mu.Lock()
						if seen[j.ID] {
							t.Errorf("duplicate claim %s", j.ID)
						}
						seen[j.ID] = true
						mu.Unlock()
						result := JobResult{State: JobCompleted, Output: []byte(`42`)}
						if err := q.Complete(ctx, ep.ID, j.ID, worker, result); err != nil {
							t.Error(err)
						}
						if err := q.Complete(ctx, ep.ID, j.ID, worker, result); err != nil {
							t.Error(err)
						}
						if err := q.Complete(ctx, ep.ID, j.ID, "impostor", result); !errors.Is(err, ErrLeaseLost) {
							t.Errorf("stale result: %v", err)
						}
					}
				}
			})
		}
		wg.Wait()
		if len(seen) != 100 {
			t.Fatalf("claimed %d", len(seen))
		}
	})
	t.Run("crash requeue drain cancel timeout and ttl", func(t *testing.T) {
		j := enqueue()
		jobs, err := q.Lease(ctx, ep.ID, "crashed", 1, time.Minute)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("lease: %v %v", jobs, err)
		}
		if drained, err := q.DrainWorker(ctx, ep.ID, "crashed"); err != nil || drained {
			t.Fatalf("drained busy worker: %v %v", drained, err)
		}
		mustExec(t, p, `UPDATE serverless_jobs SET lease_until=now()-interval '1 second' WHERE id=$1`, j.ID)
		if err := q.Complete(ctx, ep.ID, j.ID, "crashed", JobResult{State: JobCompleted}); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("expired result: %v", err)
		}
		c, err := q.ExpireLeases(ctx)
		if err != nil || c.Requeued != 1 {
			t.Fatalf("expiry: %+v %v", c, err)
		}
		jobs, err = q.Lease(ctx, ep.ID, "replacement", 1, time.Minute)
		if err != nil || len(jobs) != 1 || jobs[0].Attempts != 2 {
			t.Fatalf("requeue: %+v %v", jobs, err)
		}
		if _, err = q.Cancel(ctx, ep.ID, j.ID); err != nil {
			t.Fatal(err)
		}
		stop, err := q.Heartbeat(ctx, ep.ID, "replacement", []string{jobs[0].LeaseToken}, "test", time.Minute)
		if err != nil || len(stop) != 1 {
			t.Fatalf("stop: %v %v", stop, err)
		}
		j = enqueue()
		_, err = q.Lease(ctx, ep.ID, "timeout", 1, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, p, `UPDATE serverless_jobs SET started_at=now()-interval '2 minutes' WHERE id=$1`, j.ID)
		c, err = q.ExpireLeases(ctx)
		if err != nil || c.TimedOut != 1 {
			t.Fatalf("timeout: %+v %v", c, err)
		}
		if _, err = q.Retry(ctx, ep.ID, j.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = q.Cancel(ctx, ep.ID, j.ID); err != nil {
			t.Fatal(err)
		}
		mustExec(t, p, `UPDATE serverless_jobs SET expires_at=now()-interval '1 second' WHERE id=$1`, j.ID)
		n, _, err := q.DeleteExpired(ctx, 10, time.Hour)
		if err != nil || n != 1 {
			t.Fatalf("ttl: %d %v", n, err)
		}
		if _, err = q.Get(ctx, ep.ID, j.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
	t.Run("tenant limit and isolation", func(t *testing.T) {
		other := ep
		other.ID = "otherendpoint1"
		other.Tenant = "tenant-two"
		if err := q.UpsertEndpoint(ctx, other); err != nil {
			t.Fatal(err)
		}
		j := enqueue()
		j.ID = uuid.NewString()
		if err := q.Enqueue(ctx, j, 1); !errors.Is(err, ErrQueueFull) {
			t.Fatal(err)
		}
		jobs, err := q.Lease(ctx, other.ID, "other-worker", 1, time.Minute)
		if err != nil || len(jobs) != 0 {
			t.Fatalf("isolation: %v %v", jobs, err)
		}
		if _, _, err := q.Purge(ctx, ep.ID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("streams webhooks and idle ping", func(t *testing.T) {
		j := enqueue()
		mustExec(t, p, `UPDATE serverless_jobs SET webhook_url='https://example.com',webhook_state='pending' WHERE id=$1`, j.ID)
		if _, err := q.Heartbeat(ctx, ep.ID, "streamer", nil, "test", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Lease(ctx, ep.ID, "streamer", 1, time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := q.AppendStream(ctx, ep.ID, j.ID, "streamer", []byte(`{"output":1}`), time.Minute, ""); err != nil {
			t.Fatal(err)
		}
		if err := q.Complete(ctx, ep.ID, j.ID, "streamer", JobResult{State: JobCompleted, Output: []byte(`[]`), AggregateStream: true}); err != nil {
			t.Fatal(err)
		}
		chunks, _, err := q.ReadStream(ctx, ep.ID, j.ID, 100)
		if err != nil || len(chunks) != 1 {
			t.Fatalf("stream: %v %v", chunks, err)
		}
		chunks, _, err = q.ReadStream(ctx, ep.ID, j.ID, 100)
		if err != nil || len(chunks) != 0 {
			t.Fatalf("stream replay: %v %v", chunks, err)
		}
		deliveries, err := q.ClaimWebhooks(ctx, 10, time.Minute)
		if err != nil || len(deliveries) != 1 {
			t.Fatalf("webhooks: %v %v", deliveries, err)
		}
		if err := q.FinishWebhook(ctx, ep.ID, j.ID, true, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := q.QueueStats(ctx, ep.ID, time.Hour, 20*time.Second); err != nil {
			t.Fatal(err)
		}
	})
}
