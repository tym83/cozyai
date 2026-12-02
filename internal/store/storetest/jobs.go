package storetest

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/tym83/cozyai/internal/store"
)

// Jobs is an in-memory store.Jobs with the state machine of the
// serverless queue, enough for the gateway's batch executor.
type Jobs struct {
	mu        sync.Mutex
	endpoints map[string][]*store.Job
}

// NewJobs returns an empty fake.
func NewJobs() *Jobs { return &Jobs{endpoints: map[string][]*store.Job{}} }

// EnsureEndpoint implements store.Jobs.
func (q *Jobs) EnsureEndpoint(_ context.Context, endpointID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.endpoints[endpointID]; !ok {
		q.endpoints[endpointID] = nil
	}
	return nil
}

func (q *Jobs) find(endpointID, jobID string) *store.Job {
	for _, j := range q.endpoints[endpointID] {
		if j.ID == jobID {
			return j
		}
	}
	return nil
}

// Enqueue implements store.Jobs.
func (q *Jobs) Enqueue(_ context.Context, j store.Job, tenantOpenLimit int) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	list, ok := q.endpoints[j.EndpointID]
	if !ok {
		return store.ErrNotFound
	}
	if q.find(j.EndpointID, j.ID) != nil {
		return store.ErrConflict
	}
	open := 0
	for _, o := range list {
		if o.Tenant == j.Tenant && !o.State.Terminal() {
			open++
		}
	}
	if tenantOpenLimit > 0 && open >= tenantOpenLimit {
		return store.ErrQueueFull
	}
	j.State = store.JobInQueue
	if j.MaxAttempts == 0 {
		j.MaxAttempts = 3
	}
	j.CreatedAt = time.Now().UTC()
	c := j
	q.endpoints[j.EndpointID] = append(list, &c)
	return nil
}

// Lease implements store.Jobs.
func (q *Jobs) Lease(_ context.Context, endpointID, workerID string, leaseUntil time.Time) (store.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.endpoints[endpointID] {
		if j.State == store.JobInQueue {
			j.State = store.JobInProgress
			j.WorkerID = workerID
			lu := leaseUntil
			j.LeaseUntil = &lu
			j.Attempts++
			now := time.Now().UTC()
			j.StartedAt = &now
			return *j, nil
		}
	}
	return store.Job{}, store.ErrNotFound
}

// Heartbeat implements store.Jobs.
func (q *Jobs) Heartbeat(_ context.Context, endpointID, jobID, workerID string, leaseUntil time.Time) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	j := q.find(endpointID, jobID)
	if j == nil || j.State != store.JobInProgress || j.WorkerID != workerID {
		return false, store.ErrLeaseLost
	}
	lu := leaseUntil
	j.LeaseUntil = &lu
	return j.CancelRequested, nil
}

// Complete implements store.Jobs.
func (q *Jobs) Complete(_ context.Context, endpointID, jobID, workerID string, state store.JobState, output []byte, outputRef, errMsg string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	j := q.find(endpointID, jobID)
	if j == nil || j.State != store.JobInProgress || j.WorkerID != workerID {
		return store.ErrLeaseLost
	}
	j.State = state
	j.Output = slices.Clone(output)
	j.OutputRef = outputRef
	j.Error = errMsg
	now := time.Now().UTC()
	j.CompletedAt = &now
	return nil
}

// AppendStream implements store.Jobs.
func (q *Jobs) AppendStream(context.Context, string, string, string, int, []byte) error { return nil }

// Get implements store.Jobs.
func (q *Jobs) Get(_ context.Context, endpointID, jobID string) (store.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	j := q.find(endpointID, jobID)
	if j == nil {
		return store.Job{}, store.ErrNotFound
	}
	return *j, nil
}

// Cancel implements store.Jobs.
func (q *Jobs) Cancel(_ context.Context, endpointID, jobID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	j := q.find(endpointID, jobID)
	if j == nil {
		return store.ErrNotFound
	}
	switch j.State {
	case store.JobInQueue:
		j.State = store.JobCancelled
	case store.JobInProgress:
		j.CancelRequested = true
	}
	return nil
}

// Retry implements store.Jobs.
func (q *Jobs) Retry(_ context.Context, endpointID, jobID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	j := q.find(endpointID, jobID)
	if j == nil {
		return store.ErrNotFound
	}
	if j.State == store.JobFailed || j.State == store.JobTimedOut {
		j.State = store.JobInQueue
	}
	return nil
}

// Purge implements store.Jobs.
func (q *Jobs) Purge(_ context.Context, endpointID string) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, j := range q.endpoints[endpointID] {
		if j.State == store.JobInQueue {
			j.State = store.JobCancelled
			n++
		}
	}
	return n, nil
}

// ExpireLeases implements store.Jobs.
func (q *Jobs) ExpireLeases(_ context.Context, now time.Time) (int, int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var re, failed int
	for _, list := range q.endpoints {
		for _, j := range list {
			if j.State == store.JobInProgress && j.LeaseUntil != nil && now.After(*j.LeaseUntil) {
				if j.Attempts >= j.MaxAttempts {
					j.State = store.JobFailed
					failed++
				} else {
					j.State = store.JobInQueue
					re++
				}
			}
		}
	}
	return re, failed, nil
}

// QueueDepth implements store.Jobs.
func (q *Jobs) QueueDepth(_ context.Context, endpointID string) (int64, int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var in, prog int64
	for _, j := range q.endpoints[endpointID] {
		switch j.State {
		case store.JobInQueue:
			in++
		case store.JobInProgress:
			prog++
		}
	}
	return in, prog, nil
}

var (
	_ store.APIKeys     = (*APIKeys)(nil)
	_ store.UsageEvents = (*UsageEvents)(nil)
	_ store.Files       = (*Batches)(nil)
	_ store.Batches     = (*Batches)(nil)
	_ store.Jobs        = (*Jobs)(nil)
)
