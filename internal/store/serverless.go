package store

import (
	"context"
	"time"
)

// JobState is the serverless job state machine:
// IN_QUEUE → IN_PROGRESS → COMPLETED | FAILED | CANCELLED | TIMED_OUT, and
// IN_PROGRESS → IN_QUEUE when a lease expires with attempts left.
type JobState string

const (
	JobInQueue    JobState = "IN_QUEUE"
	JobInProgress JobState = "IN_PROGRESS"
	JobCompleted  JobState = "COMPLETED"
	JobFailed     JobState = "FAILED"
	JobCancelled  JobState = "CANCELLED"
	JobTimedOut   JobState = "TIMED_OUT"
)

// Terminal reports whether no further transition is possible (except
// /retry, which re-enqueues a FAILED or TIMED_OUT job as a new attempt).
func (s JobState) Terminal() bool {
	switch s {
	case JobCompleted, JobFailed, JobCancelled, JobTimedOut:
		return true
	}
	return false
}

// Job is a serverless job.
type Job struct {
	EndpointID       string
	ID               string // UUID
	LeaseToken       string // Opaque per-attempt SDK job id; fences late results.
	Tenant           string
	State            JobState
	Input            []byte // inline JSON, up to InlineLimit
	InputRef         string // blob reference for larger inputs
	Output           []byte // inline JSON
	OutputRef        string
	Error            string
	Attempts         int
	MaxAttempts      int
	Retries          int
	WorkerID         string
	LeaseUntil       *time.Time
	CancelRequested  bool
	ExecutionTimeout time.Duration
	// TTL is how long the result stays retrievable after the job ends.
	TTL time.Duration
	// QueueDeadline ends a job still queued at that time as TIMED_OUT.
	QueueDeadline *time.Time
	LowPriority   bool
	WebhookURL    string
	CreatedAt     time.Time
	StartedAt     *time.Time
	CompletedAt   *time.Time
	ExpiresAt     *time.Time
}

// InlineLimit is the largest input or output stored inline (1 MiB).
const InlineLimit = 1 << 20

// SuspendReason says why a serverless endpoint refuses new jobs.
type SuspendReason string

const (
	NotSuspended     SuspendReason = ""
	SuspendedByUser  SuspendReason = "user"
	SuspendedByUsage SuspendReason = "usage"
)

// ServerlessEndpoint is the projection of a ServerlessEndpoint object that
// the controller registers with the serverless API.
type ServerlessEndpoint struct {
	ID               string
	Tenant           string
	MaxAttempts      int
	ExecutionTimeout time.Duration
	ResultTTL        time.Duration
	// QueueLimit is the tenant's open-job limit; 0 means the server default.
	QueueLimit int
	Suspended  SuspendReason
	// WorkerTokenHMAC is the keyed digest of the per-endpoint worker token.
	WorkerTokenHMAC []byte
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// JobResult is what a worker reports for a job it holds.
type JobResult struct {
	LeaseToken string
	// State is JobCompleted or JobFailed.
	State     JobState
	Output    []byte
	OutputRef string
	Error     string
	// AggregateStream replaces an empty output with the outputs of the
	// job's stream chunks, in order.
	AggregateStream bool
	// StopPod asks the scaler to replace the worker (refresh_worker).
	StopPod bool
}

// ExpireCounts reports what one ExpireLeases pass changed.
type ExpireCounts struct {
	Requeued    int
	Failed      int
	TimedOut    int
	QueueExpiry int
}

// WorkerInfo is the presence of one worker as the serverless API sees it.
type WorkerInfo struct {
	ID        string
	FirstSeen time.Time
	LastSeen  time.Time
	// IdleSince is the end of the worker's last job, or FirstSeen.
	IdleSince time.Time
	// Busy is true while the worker holds a lease or reported a running
	// job in its last ping.
	Busy             bool
	Draining         bool
	RefreshRequested bool
	// Stuck is true when the worker keeps reporting a job that the platform
	// ended (cancelled or timed out) longer than the stop grace ago: it did
	// not honour the stop signal and must be deleted.
	Stuck      bool
	SDKVersion string
}

// QueueStats is the queue of one endpoint for /health and the scaler.
type QueueStats struct {
	ScalingQueue   int64 // Queued jobs excluding lowPriority, used to wake workers.
	InQueue        int64
	InProgress     int64
	Completed      int64
	Failed         int64
	Cancelled      int64
	TimedOut       int64
	Retried        int64
	OldestQueuedAt *time.Time
	Workers        []WorkerInfo
}

// StreamChunk is one partial output of a job, as posted by the worker.
type StreamChunk struct {
	Seq  int
	Data []byte
}

// Jobs is owned by the serverless API. The scaler reads the queue through
// the serverless API's internal endpoint, not the table. All times are
// taken from the database clock, so replicas never disagree about leases.
type Jobs interface {
	// UpsertEndpoint registers or updates an endpoint and creates its
	// partition; it must succeed before the first Enqueue.
	UpsertEndpoint(ctx context.Context, e ServerlessEndpoint) error
	GetEndpoint(ctx context.Context, endpointID string) (ServerlessEndpoint, error)
	// DeleteEndpoint deletes the endpoint, its jobs, workers and partition,
	// and returns the blob references of the deleted jobs.
	DeleteEndpoint(ctx context.Context, endpointID string) (refs []string, err error)

	// Enqueue adds a job; ErrQueueFull when the tenant already has
	// tenantOpenLimit jobs queued or in progress (0 means no limit).
	Enqueue(ctx context.Context, j Job, tenantOpenLimit int) error
	// Lease hands up to n oldest queued jobs to a worker for leaseFor,
	// incrementing their attempts. A draining or refreshing worker and a
	// suspended endpoint get none. An empty result is not an error.
	Lease(ctx context.Context, endpointID, workerID string, n int, leaseFor time.Duration) ([]Job, error)
	// Heartbeat records a ping: it extends the leases of the reported jobs
	// that the worker still holds and returns the reported ids it no longer
	// holds (stopped, requeued or unknown).
	Heartbeat(ctx context.Context, endpointID, workerID string, jobIDs []string, sdkVersion string, leaseFor time.Duration) (stop []string, err error)
	// StopSignals returns, once, the jobs that ended (CANCELLED, TIMED_OUT)
	// while the worker held them.
	StopSignals(ctx context.Context, endpointID, workerID string) ([]string, error)
	// Complete moves a leased job to a terminal state; ErrLeaseLost if the
	// worker no longer holds it, which guarantees at most one COMPLETED.
	// Repeating the same completion by the same worker is a no-op.
	Complete(ctx context.Context, endpointID, jobID, workerID string, r JobResult) error
	// AppendStream stores a partial output of a leased job and extends the
	// lease; ErrLeaseLost if the worker no longer holds it.
	AppendStream(ctx context.Context, endpointID, jobID, workerID string, data []byte, leaseFor time.Duration, leaseToken string) (seq int, err error)
	// ReadStream returns up to limit chunks that no earlier ReadStream
	// returned, and the job state read before them.
	ReadStream(ctx context.Context, endpointID, jobID string, limit int) ([]StreamChunk, Job, error)
	Get(ctx context.Context, endpointID, jobID string) (Job, error)
	GetByLease(ctx context.Context, endpointID, workerID, leaseToken string) (Job, error)
	// Cancel ends a queued or running job as CANCELLED and returns it; a job
	// already in a terminal state is returned unchanged.
	Cancel(ctx context.Context, endpointID, jobID string) (Job, error)
	// Retry re-enqueues a FAILED or TIMED_OUT job with the same id and
	// input; ErrConflict in any other state.
	Retry(ctx context.Context, endpointID, jobID string) (Job, error)
	// Purge deletes the queued jobs of an endpoint and returns their blob
	// references.
	Purge(ctx context.Context, endpointID string) (removed int, refs []string, err error)
	// ExpireLeases ends IN_PROGRESS jobs past their execution timeout as
	// TIMED_OUT, returns expired leases to IN_QUEUE (or FAILED when the
	// attempts are exhausted), and ends jobs queued past their deadline as
	// TIMED_OUT. Safe to run on every replica at once.
	ExpireLeases(ctx context.Context) (ExpireCounts, error)
	// DeleteExpired deletes up to limit jobs whose result TTL passed, and
	// workers unseen for longer than workerTTL; it returns blob references.
	DeleteExpired(ctx context.Context, limit int, workerTTL time.Duration) (deleted int, refs []string, err error)
	// QueueStats reads the queue and the workers seen within workerWindow.
	QueueStats(ctx context.Context, endpointID string, workerWindow, stopGrace time.Duration) (QueueStats, error)
	// DrainWorker marks a worker so that it takes no more jobs, unless it
	// holds a lease; it reports whether the worker is now drained.
	DrainWorker(ctx context.Context, endpointID, workerID string) (bool, error)
	// ClaimWebhooks returns up to limit jobs whose webhook is due and pushes
	// their next attempt claimFor into the future, so that one replica
	// delivers each attempt.
	ClaimWebhooks(ctx context.Context, limit int, claimFor time.Duration) ([]WebhookDelivery, error)
	// FinishWebhook records a delivery attempt: delivered, failed for good
	// (retryAfter 0) or retried after retryAfter.
	FinishWebhook(ctx context.Context, endpointID, jobID, claimToken string, delivered bool, retryAfter time.Duration) error
	// Listen calls fn with every serverless notification (NotifyKind
	// prefixed, see NotifyChannelServerless) until ctx ends.
	Listen(ctx context.Context, fn func(payload string)) error
}

// WebhookDelivery is a due webhook with the job snapshot it reports.
type WebhookDelivery struct {
	ClaimToken string // Fences late delivery acknowledgements after retry/reclaim.
	Job        Job
	Attempts   int // including the claimed one
}

// NotifyChannelServerless carries "<kind>:<endpoint id>[:<job id>]" where
// kind is NotifyQueued, NotifyDone, NotifyStream or NotifyStop.
const NotifyChannelServerless = "cozyai_serverless"

// Notification kinds on NotifyChannelServerless.
const (
	NotifyQueued = "q" // a job was queued (payload has no job id)
	NotifyDone   = "d" // a job reached a terminal state
	NotifyStream = "s" // a stream chunk was appended
	NotifyStop   = "x" // a worker has a stop signal (payload job id is the worker id)
)
