package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGJobs implements Jobs on the platform Postgres. Durations travel as
// microseconds and every time comes from the database clock.
type PGJobs struct {
	pool *pgxpool.Pool
}

var _ Jobs = (*PGJobs)(nil)

// NewPGJobs returns the Postgres job queue.
func NewPGJobs(pool *pgxpool.Pool) *PGJobs { return &PGJobs{pool: pool} }

func us(d time.Duration) int64 { return d.Microseconds() }

const usInterval = "* interval '1 microsecond'"

// jobColumns is the select list scanned by scanJob.
const jobColumns = `endpoint_id, id::text, tenant, state, input, coalesce(input_ref, ''),
	output, coalesce(output_ref, ''), coalesce(error, ''), attempts, max_attempts, retries,
	coalesce(worker_id, ''), lease_until, cancel_requested,
	(extract(epoch from execution_timeout) * 1000000)::bigint,
	(extract(epoch from ttl) * 1000000)::bigint,
	queue_deadline, low_priority, coalesce(webhook_url, ''),
	created_at, started_at, completed_at, expires_at, coalesce(lease_token::text, '')`

func scanJob(row pgx.Row) (Job, error) {
	var j Job
	var state string
	var execUS, ttlUS int64
	err := row.Scan(&j.EndpointID, &j.ID, &j.Tenant, &state, &j.Input, &j.InputRef,
		&j.Output, &j.OutputRef, &j.Error, &j.Attempts, &j.MaxAttempts, &j.Retries,
		&j.WorkerID, &j.LeaseUntil, &j.CancelRequested, &execUS, &ttlUS,
		&j.QueueDeadline, &j.LowPriority, &j.WebhookURL,
		&j.CreatedAt, &j.StartedAt, &j.CompletedAt, &j.ExpiresAt, &j.LeaseToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	j.State = JobState(state)
	j.ExecutionTimeout = time.Duration(execUS) * time.Microsecond
	j.TTL = time.Duration(ttlUS) * time.Microsecond
	return j, nil
}

func collectJobs(rows pgx.Rows) ([]Job, error) {
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// validJobID reports whether id can be a job id; anything else is unknown
// without a database round trip (and without a uuid cast error).
func validJobID(id string) bool {
	_, err := uuid.Parse(id)
	return err == nil && len(id) == 36
}

func notify(ctx context.Context, tx pgx.Tx, kind, endpointID, id string) error {
	payload := kind + ":" + endpointID
	if id != "" {
		payload += ":" + id
	}
	_, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", NotifyChannelServerless, payload)
	return err
}

func (s *PGJobs) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, fn)
}

// UpsertEndpoint implements Jobs.
func (s *PGJobs) UpsertEndpoint(ctx context.Context, e ServerlessEndpoint) error {
	if e.ID == "" || e.Tenant == "" || e.MaxAttempts < 1 {
		return fmt.Errorf("serverless endpoint: id, tenant and maxAttempts are required")
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
INSERT INTO serverless_endpoints (endpoint_id, tenant, max_attempts, execution_timeout, result_ttl,
	queue_limit, suspended, worker_token_hmac)
VALUES ($1, $2, $3, $4 `+usInterval+`, $5 `+usInterval+`, $6, $7, $8)
ON CONFLICT (endpoint_id) DO UPDATE SET
	tenant = EXCLUDED.tenant, max_attempts = EXCLUDED.max_attempts,
	execution_timeout = EXCLUDED.execution_timeout, result_ttl = EXCLUDED.result_ttl,
	queue_limit = EXCLUDED.queue_limit, suspended = EXCLUDED.suspended,
	worker_token_hmac = EXCLUDED.worker_token_hmac, updated_at = now()`,
			e.ID, e.Tenant, e.MaxAttempts, us(e.ExecutionTimeout), us(e.ResultTTL),
			e.QueueLimit, string(e.Suspended), e.WorkerTokenHMAC)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT cozyai_ensure_job_partition($1)", e.ID); err != nil {
			return err
		}
		// Waiting workers re-check a resumed endpoint at once.
		return notify(ctx, tx, NotifyQueued, e.ID, "")
	})
}

// GetEndpoint implements Jobs.
func (s *PGJobs) GetEndpoint(ctx context.Context, endpointID string) (ServerlessEndpoint, error) {
	var e ServerlessEndpoint
	var execUS, ttlUS int64
	var susp string
	err := s.pool.QueryRow(ctx, `
SELECT endpoint_id, tenant, max_attempts,
	(extract(epoch from execution_timeout) * 1000000)::bigint,
	(extract(epoch from result_ttl) * 1000000)::bigint,
	queue_limit, suspended, worker_token_hmac, created_at, updated_at
FROM serverless_endpoints WHERE endpoint_id = $1`, endpointID).Scan(
		&e.ID, &e.Tenant, &e.MaxAttempts, &execUS, &ttlUS, &e.QueueLimit, &susp,
		&e.WorkerTokenHMAC, &e.CreatedAt, &e.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, ErrNotFound
	}
	e.ExecutionTimeout = time.Duration(execUS) * time.Microsecond
	e.ResultTTL = time.Duration(ttlUS) * time.Microsecond
	e.Suspended = SuspendReason(susp)
	return e, err
}

// DeleteEndpoint implements Jobs.
func (s *PGJobs) DeleteEndpoint(ctx context.Context, endpointID string) ([]string, error) {
	var refs []string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
DELETE FROM serverless_jobs WHERE endpoint_id = $1
RETURNING coalesce(input_ref, ''), coalesce(output_ref, '')`, endpointID)
		if err != nil {
			return err
		}
		refs, err = collectRefs(rows)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM serverless_workers WHERE endpoint_id = $1", endpointID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "DELETE FROM serverless_endpoints WHERE endpoint_id = $1", endpointID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		_, err = tx.Exec(ctx, "SELECT cozyai_drop_job_partition($1)", endpointID)
		return err
	})
	return refs, err
}

func collectRefs(rows pgx.Rows) ([]string, error) {
	defer rows.Close()
	var refs []string
	for rows.Next() {
		var in, out string
		if err := rows.Scan(&in, &out); err != nil {
			return nil, err
		}
		for _, r := range []string{in, out} {
			if r != "" {
				refs = append(refs, r)
			}
		}
	}
	return refs, rows.Err()
}

// Enqueue implements Jobs.
func (s *PGJobs) Enqueue(ctx context.Context, j Job, tenantOpenLimit int) error {
	if !validJobID(j.ID) {
		return fmt.Errorf("job id %q is not a UUID", j.ID)
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var suspended string
		if err := tx.QueryRow(ctx, `SELECT suspended FROM serverless_endpoints WHERE endpoint_id=$1 AND tenant=$2 FOR SHARE`, j.EndpointID, j.Tenant).Scan(&suspended); err != nil {
			return err
		}
		if suspended != "" {
			return ErrConflict
		}
		if tenantOpenLimit > 0 {
			// Serialise the count and the insert per tenant, so concurrent
			// /run calls cannot overshoot the limit.
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('cozyai-sls:' || $1, 0))", j.Tenant); err != nil {
				return err
			}
			var open int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM serverless_jobs
WHERE tenant = $1 AND state IN ('IN_QUEUE', 'IN_PROGRESS')`, j.Tenant).Scan(&open); err != nil {
				return err
			}
			if open >= tenantOpenLimit {
				return ErrQueueFull
			}
		}
		var webhookURL, webhookState any
		if j.WebhookURL != "" {
			webhookURL, webhookState = j.WebhookURL, "pending"
		}
		var input any
		if j.InputRef == "" {
			input = j.Input
		}
		_, err := tx.Exec(ctx, `
INSERT INTO serverless_jobs (endpoint_id, id, tenant, input, input_ref, max_attempts,
	execution_timeout, ttl, queue_deadline, low_priority, webhook_url, webhook_state)
VALUES ($1, $2::uuid, $3, $4, nullif($5, ''), $6, $7 `+usInterval+`, $8 `+usInterval+`, $9, $10, $11, $12)`,
			j.EndpointID, j.ID, j.Tenant, input, j.InputRef, j.MaxAttempts,
			us(j.ExecutionTimeout), us(j.TTL), j.QueueDeadline, j.LowPriority, webhookURL, webhookState)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		return notify(ctx, tx, NotifyQueued, j.EndpointID, "")
	})
}

// touchWorker records that a worker was seen and returns whether it may take
// jobs. It locks the worker row until the transaction ends, which orders it
// against DrainWorker.
func touchWorker(ctx context.Context, tx pgx.Tx, endpointID, workerID string) (canTake bool, err error) {
	var draining, refresh bool
	var suspended string
	err = tx.QueryRow(ctx, `
WITH w AS (
	INSERT INTO serverless_workers (endpoint_id, worker_id) VALUES ($1, $2)
	ON CONFLICT (endpoint_id, worker_id) DO UPDATE SET last_seen = now()
	RETURNING draining, refresh_requested)
SELECT w.draining, w.refresh_requested, coalesce(e.suspended, 'missing')
FROM w LEFT JOIN serverless_endpoints e ON e.endpoint_id = $1`, endpointID, workerID).Scan(&draining, &refresh, &suspended)
	if err != nil {
		return false, err
	}
	return !draining && !refresh && suspended == "", nil
}

// Lease implements Jobs.
func (s *PGJobs) Lease(ctx context.Context, endpointID, workerID string, n int, leaseFor time.Duration) ([]Job, error) {
	if n < 1 {
		n = 1
	}
	var jobs []Job
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		ok, err := touchWorker(ctx, tx, endpointID, workerID)
		if err != nil || !ok {
			return err
		}
		rows, err := tx.Query(ctx, `
WITH q AS MATERIALIZED (
 SELECT id FROM serverless_jobs
 WHERE endpoint_id = $1 AND state = 'IN_QUEUE' AND (queue_deadline IS NULL OR queue_deadline > now())
 ORDER BY low_priority, created_at LIMIT $3 FOR UPDATE SKIP LOCKED)
UPDATE serverless_jobs j SET state = 'IN_PROGRESS', worker_id = $2, attempts = j.attempts + 1,
 lease_token = gen_random_uuid(), lease_until = now() + $4 `+usInterval+`, started_at = now(), cancel_requested = false
FROM q
WHERE j.endpoint_id = $1 AND j.id = q.id
RETURNING `+prefixed("j.", jobColumns), endpointID, workerID, n, us(leaseFor))
		if err != nil {
			return err
		}
		jobs, err = collectJobs(rows)
		if err != nil || len(jobs) == 0 {
			return err
		}
		slices.SortFunc(jobs, func(a, b Job) int { return a.CreatedAt.Compare(b.CreatedAt) })
		_, err = tx.Exec(ctx, `UPDATE serverless_workers SET last_busy = now()
WHERE endpoint_id = $1 AND worker_id = $2`, endpointID, workerID)
		return err
	})
	return jobs, err
}

// prefixed qualifies the plain column references of a select list.
func prefixed(p, cols string) string {
	r := strings.NewReplacer(
		"endpoint_id,", p+"endpoint_id,", "id::text", p+"id::text", "tenant,", p+"tenant,",
		" state,", " "+p+"state,", " input,", " "+p+"input,", "(input_ref", "("+p+"input_ref",
		"\toutput,", "\t"+p+"output,", "(output_ref", "("+p+"output_ref", "(error", "("+p+"error",
		" attempts,", " "+p+"attempts,", "max_attempts", p+"max_attempts", "retries", p+"retries",
		"(worker_id", "("+p+"worker_id", "lease_until", p+"lease_until", "cancel_requested", p+"cancel_requested",
		"(execution_timeout", "("+p+"execution_timeout", "(ttl", "("+p+"ttl",
		"queue_deadline", p+"queue_deadline", "low_priority", p+"low_priority", "(webhook_url", "("+p+"webhook_url",
		"created_at", p+"created_at", "started_at", p+"started_at", "completed_at", p+"completed_at", "expires_at", p+"expires_at", "lease_token", p+"lease_token",
	)
	return r.Replace(cols)
}

// Heartbeat implements Jobs.
func (s *PGJobs) Heartbeat(ctx context.Context, endpointID, workerID string, jobIDs []string, sdkVersion string, leaseFor time.Duration) ([]string, error) {
	valid := []string{}
	var stop []string
	for _, id := range jobIDs {
		if validJobID(id) {
			valid = append(valid, id)
		} else if id != "" {
			stop = append(stop, id)
		}
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
INSERT INTO serverless_workers (endpoint_id, worker_id, reported_jobs, sdk_version, last_busy)
VALUES ($1, $2, $3, $4, CASE WHEN cardinality($3::text[]) > 0 THEN now() END)
ON CONFLICT (endpoint_id, worker_id) DO UPDATE SET last_seen = now(),
	reported_jobs = EXCLUDED.reported_jobs, sdk_version = EXCLUDED.sdk_version,
	last_busy = CASE WHEN cardinality(EXCLUDED.reported_jobs) > 0 THEN now() ELSE serverless_workers.last_busy END`,
			endpointID, workerID, valid, sdkVersion)
		if err != nil || len(valid) == 0 {
			return err
		}
		rows, err := tx.Query(ctx, `
UPDATE serverless_jobs SET lease_until = greatest(lease_until, now() + $4 `+usInterval+`)
WHERE endpoint_id = $1 AND lease_token = ANY($3::uuid[]) AND state = 'IN_PROGRESS' AND worker_id = $2 AND lease_until > now() AND started_at + execution_timeout > now() AND (queue_deadline IS NULL OR queue_deadline>now())
RETURNING lease_token::text`, endpointID, workerID, valid, us(leaseFor))
		if err != nil {
			return err
		}
		held, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range valid {
			if !slices.Contains(held, id) {
				stop = append(stop, id)
			}
		}
		return nil
	})
	return stop, err
}

// StopSignals implements Jobs.
func (s *PGJobs) StopSignals(ctx context.Context, endpointID, workerID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
UPDATE serverless_jobs SET stop_sent_at = now()
WHERE endpoint_id = $1 AND worker_id = $2 AND stop_sent_at IS NULL AND state IN ('CANCELLED', 'TIMED_OUT')
RETURNING lease_token::text`, endpointID, workerID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// terminalSet is the SET list shared by every move into a terminal state.
const terminalSet = `lease_until = NULL, completed_at = now(), expires_at = now() + ttl,
	webhook_next_at = CASE WHEN webhook_state = 'pending' THEN now() END`

// Complete implements Jobs.
func (s *PGJobs) Complete(ctx context.Context, endpointID, jobID, workerID string, r JobResult) error {
	if r.State != JobCompleted && r.State != JobFailed {
		return fmt.Errorf("complete: state %s is not COMPLETED or FAILED", r.State)
	}
	if !validJobID(jobID) {
		return ErrNotFound
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if r.StopPod {
			if _, err := tx.Exec(ctx, `UPDATE serverless_workers SET refresh_requested = true
WHERE endpoint_id = $1 AND worker_id = $2`, endpointID, workerID); err != nil {
				return err
			}
		}
		var output any
		if r.OutputRef == "" && r.Output != nil {
			output = r.Output
		}
		tag, err := tx.Exec(ctx, `
UPDATE serverless_jobs SET state = $4, `+terminalSet+`,
	output = CASE
		WHEN $7 AND nullif($6, '') IS NULL AND ($5::jsonb IS NULL OR $5::jsonb = '[]'::jsonb) THEN
			(SELECT coalesce(jsonb_agg(data -> 'output' ORDER BY seq), '[]'::jsonb) FROM serverless_job_stream
			 WHERE endpoint_id = $1 AND job_id = $2::uuid)
		ELSE $5::jsonb END,
	output_ref = nullif($6, ''), error = nullif($8, '')
WHERE endpoint_id = $1 AND id = $2::uuid AND state = 'IN_PROGRESS' AND worker_id = $3 AND lease_until > now() AND started_at + execution_timeout > now() AND (queue_deadline IS NULL OR queue_deadline>now()) AND ($9 = '' OR lease_token::text = $9)`,
			endpointID, jobID, workerID, string(r.State), output, r.OutputRef, r.AggregateStream, r.Error, r.LeaseToken)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// A repeated completion by the same worker is a no-op.
			var state, worker, token string
			err := tx.QueryRow(ctx, `SELECT state, coalesce(worker_id, ''), coalesce(lease_token::text, '') FROM serverless_jobs
WHERE endpoint_id = $1 AND id = $2::uuid`, endpointID, jobID).Scan(&state, &worker, &token)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if state == string(r.State) && worker == workerID && (r.LeaseToken == "" || token == r.LeaseToken) {
				return nil
			}
			return ErrLeaseLost
		}
		if _, err := tx.Exec(ctx, `UPDATE serverless_workers SET last_busy = now(),
	reported_jobs = array_remove(reported_jobs, (SELECT lease_token::text FROM serverless_jobs WHERE endpoint_id=$1 AND id=$3::uuid))
WHERE endpoint_id = $1 AND worker_id = $2`, endpointID, workerID, jobID); err != nil {
			return err
		}
		return notify(ctx, tx, NotifyDone, endpointID, jobID)
	})
}

// AppendStream implements Jobs.
func (s *PGJobs) AppendStream(ctx context.Context, endpointID, jobID, workerID string, data []byte, leaseFor time.Duration, leaseToken string) (int, error) {
	if !validJobID(jobID) {
		return 0, ErrNotFound
	}
	var seq int
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
UPDATE serverless_jobs SET stream_seq = stream_seq + 1,
	lease_until = greatest(lease_until, now() + $4 `+usInterval+`)
WHERE endpoint_id = $1 AND id = $2::uuid AND state = 'IN_PROGRESS' AND worker_id = $3 AND lease_until > now() AND started_at + execution_timeout > now() AND (queue_deadline IS NULL OR queue_deadline>now())
AND ($5 = '' OR lease_token::text = $5)
RETURNING stream_seq`, endpointID, jobID, workerID, us(leaseFor), leaseToken).Scan(&seq)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrLeaseLost
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO serverless_job_stream (endpoint_id, job_id, seq, data)
VALUES ($1, $2::uuid, $3, $4)`, endpointID, jobID, seq, data); err != nil {
			return err
		}
		return notify(ctx, tx, NotifyStream, endpointID, jobID)
	})
	return seq, err
}

// ReadStream implements Jobs.
func (s *PGJobs) ReadStream(ctx context.Context, endpointID, jobID string, limit int) ([]StreamChunk, Job, error) {
	if !validJobID(jobID) {
		return nil, Job{}, ErrNotFound
	}
	var chunks []StreamChunk
	var job Job
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		job, err = scanJob(tx.QueryRow(ctx, `SELECT `+jobColumns+` FROM serverless_jobs
WHERE endpoint_id = $1 AND id = $2::uuid AND (expires_at IS NULL OR expires_at>now()) AND (queue_deadline IS NULL OR queue_deadline>now()) FOR UPDATE`, endpointID, jobID))
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
SELECT seq, data FROM serverless_job_stream
WHERE endpoint_id = $1 AND job_id = $2::uuid
	AND seq > (SELECT stream_read FROM serverless_jobs WHERE endpoint_id = $1 AND id = $2::uuid)
ORDER BY seq LIMIT $3`, endpointID, jobID, limit)
		if err != nil {
			return err
		}
		chunks, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (StreamChunk, error) {
			var c StreamChunk
			err := r.Scan(&c.Seq, &c.Data)
			return c, err
		})
		if err != nil || len(chunks) == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE serverless_jobs SET stream_read = $3
WHERE endpoint_id = $1 AND id = $2::uuid`, endpointID, jobID, chunks[len(chunks)-1].Seq)
		return err
	})
	return chunks, job, err
}

// Get implements Jobs.
func (s *PGJobs) Get(ctx context.Context, endpointID, jobID string) (Job, error) {
	if !validJobID(jobID) {
		return Job{}, ErrNotFound
	}
	return scanJob(s.pool.QueryRow(ctx, `SELECT `+jobColumns+` FROM serverless_jobs
WHERE endpoint_id = $1 AND id = $2::uuid AND (expires_at IS NULL OR expires_at>now()) AND (queue_deadline IS NULL OR queue_deadline>now())`, endpointID, jobID))
}

// Cancel implements Jobs.
func (s *PGJobs) Cancel(ctx context.Context, endpointID, jobID string) (Job, error) {
	if !validJobID(jobID) {
		return Job{}, ErrNotFound
	}
	var job Job
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		job, err = scanJob(tx.QueryRow(ctx, `
UPDATE serverless_jobs SET state = 'CANCELLED', `+terminalSet+`,
	cancel_requested = (state = 'IN_PROGRESS')
WHERE endpoint_id = $1 AND id = $2::uuid AND state IN ('IN_QUEUE', 'IN_PROGRESS')
RETURNING `+jobColumns, endpointID, jobID))
		if errors.Is(err, ErrNotFound) {
			job, err = scanJob(tx.QueryRow(ctx, `SELECT `+jobColumns+` FROM serverless_jobs
WHERE endpoint_id = $1 AND id = $2::uuid`, endpointID, jobID))
			return err
		}
		if err != nil {
			return err
		}
		if job.CancelRequested && job.WorkerID != "" {
			if err := notify(ctx, tx, NotifyStop, endpointID, job.WorkerID); err != nil {
				return err
			}
		}
		return notify(ctx, tx, NotifyDone, endpointID, jobID)
	})
	return job, err
}

// Retry implements Jobs.
func (s *PGJobs) Retry(ctx context.Context, endpointID, jobID string) (Job, error) {
	if !validJobID(jobID) {
		return Job{}, ErrNotFound
	}
	var job Job
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		var tenant string
		var limit int
		if err = tx.QueryRow(ctx, `SELECT tenant, CASE WHEN queue_limit=0 THEN 10000 ELSE queue_limit END FROM serverless_endpoints WHERE endpoint_id=$1 AND suspended='' FOR SHARE`, endpointID).Scan(&tenant, &limit); err != nil {
			return ErrConflict
		}
		if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('cozyai-sls:' || $1, 0))", tenant); err != nil {
			return err
		}
		var open int
		if err = tx.QueryRow(ctx, `SELECT count(*) FROM serverless_jobs WHERE tenant=$1 AND state IN ('IN_QUEUE','IN_PROGRESS')`, tenant).Scan(&open); err != nil {
			return err
		}
		if open >= limit {
			return ErrQueueFull
		}
		job, err = scanJob(tx.QueryRow(ctx, `
UPDATE serverless_jobs SET state = 'IN_QUEUE', retries = retries + 1, attempts = 0,
	output = NULL, output_ref = NULL, error = NULL, worker_id = NULL, lease_until = NULL,
	cancel_requested = false, started_at = NULL, completed_at = NULL, expires_at = NULL,
	stream_seq = 0, stream_read = 0, stop_sent_at = NULL,
	webhook_state = CASE WHEN webhook_url IS NOT NULL THEN 'pending' END,
	webhook_attempts = 0, webhook_next_at = NULL, webhook_claim_token = NULL
WHERE endpoint_id = $1 AND id = $2::uuid AND state IN ('FAILED', 'TIMED_OUT') AND (queue_deadline IS NULL OR queue_deadline>now()) AND (expires_at IS NULL OR expires_at>now())
RETURNING `+jobColumns, endpointID, jobID))
		if errors.Is(err, ErrNotFound) {
			if _, gerr := scanJob(tx.QueryRow(ctx, `SELECT `+jobColumns+` FROM serverless_jobs
WHERE endpoint_id = $1 AND id = $2::uuid`, endpointID, jobID)); gerr != nil {
				return gerr
			}
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM serverless_job_stream WHERE endpoint_id = $1 AND job_id = $2::uuid`,
			endpointID, jobID); err != nil {
			return err
		}
		return notify(ctx, tx, NotifyQueued, endpointID, "")
	})
	return job, err
}

// Purge implements Jobs.
func (s *PGJobs) Purge(ctx context.Context, endpointID string) (int, []string, error) {
	var refs []string
	var n int
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
DELETE FROM serverless_jobs WHERE endpoint_id = $1 AND state = 'IN_QUEUE'
RETURNING coalesce(input_ref, ''), coalesce(output_ref, '')`, endpointID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			n++
			var in, out string
			if err := rows.Scan(&in, &out); err != nil {
				return err
			}
			for _, r := range []string{in, out} {
				if r != "" {
					refs = append(refs, r)
				}
			}
		}
		return rows.Err()
	})
	return n, refs, err
}

// ExpireLeases implements Jobs.
func (s *PGJobs) ExpireLeases(ctx context.Context) (ExpireCounts, error) {
	var c ExpireCounts
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		type step struct {
			sql  string
			n    *int
			kind string
		}
		steps := []step{
			{`UPDATE serverless_jobs SET state = 'TIMED_OUT', ` + terminalSet + `,
	error = 'execution timeout exceeded'
WHERE state = 'IN_PROGRESS' AND (started_at + execution_timeout < now() OR queue_deadline < now())
RETURNING endpoint_id, id::text, coalesce(worker_id, '')`, &c.TimedOut, NotifyDone},
			{`UPDATE serverless_jobs SET state = 'FAILED', ` + terminalSet + `,
	error = format('worker lost the job %s times (lease expired)', attempts)
WHERE state = 'IN_PROGRESS' AND lease_until < now() AND attempts >= max_attempts
RETURNING endpoint_id, id::text, ''`, &c.Failed, NotifyDone},
			{`UPDATE serverless_jobs SET state = 'IN_QUEUE', lease_until = NULL, worker_id = NULL,
	started_at = NULL, stream_seq = 0, stream_read = 0
WHERE state = 'IN_PROGRESS' AND lease_until < now() AND attempts < max_attempts
RETURNING endpoint_id, id::text, ''`, &c.Requeued, NotifyQueued},
			{`UPDATE serverless_jobs SET state = 'TIMED_OUT', ` + terminalSet + `,
	error = 'job TTL expired in the queue'
WHERE state = 'IN_QUEUE' AND queue_deadline < now()
RETURNING endpoint_id, id::text, ''`, &c.QueueExpiry, NotifyDone},
		}
		for _, st := range steps {
			rows, err := tx.Query(ctx, st.sql)
			if err != nil {
				return err
			}
			type hit struct{ ep, id, worker string }
			hits, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (hit, error) {
				var h hit
				err := r.Scan(&h.ep, &h.id, &h.worker)
				return h, err
			})
			if err != nil {
				return err
			}
			*st.n = len(hits)
			for _, h := range hits {
				if st.kind == NotifyQueued {
					// A requeued job restarts its stream.
					if _, err := tx.Exec(ctx, `DELETE FROM serverless_job_stream WHERE endpoint_id = $1 AND job_id = $2::uuid`, h.ep, h.id); err != nil {
						return err
					}
					if err := notify(ctx, tx, NotifyQueued, h.ep, ""); err != nil {
						return err
					}
					continue
				}
				if h.worker != "" {
					if err := notify(ctx, tx, NotifyStop, h.ep, h.worker); err != nil {
						return err
					}
				}
				if err := notify(ctx, tx, NotifyDone, h.ep, h.id); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return c, err
}

// DeleteExpired implements Jobs.
func (s *PGJobs) DeleteExpired(ctx context.Context, limit int, workerTTL time.Duration) (int, []string, error) {
	rows, err := s.pool.Query(ctx, `
DELETE FROM serverless_jobs j USING (
	SELECT endpoint_id, id FROM serverless_jobs WHERE (expires_at < now() AND webhook_state IS DISTINCT FROM 'pending') OR queue_deadline < now()-interval '60 seconds' ORDER BY expires_at LIMIT $1
	FOR UPDATE SKIP LOCKED) x
WHERE j.endpoint_id = x.endpoint_id AND j.id = x.id
RETURNING coalesce(j.input_ref, ''), coalesce(j.output_ref, '')`, limit)
	if err != nil {
		return 0, nil, err
	}
	var n int
	var refs []string
	for rows.Next() {
		n++
		var in, out string
		if err := rows.Scan(&in, &out); err != nil {
			rows.Close()
			return 0, nil, err
		}
		for _, r := range []string{in, out} {
			if r != "" {
				refs = append(refs, r)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	_, err = s.pool.Exec(ctx, `DELETE FROM serverless_workers w WHERE last_seen < now() - $1 `+usInterval+`
	AND NOT EXISTS (SELECT 1 FROM serverless_jobs j WHERE j.endpoint_id = w.endpoint_id
		AND j.worker_id = w.worker_id AND j.state = 'IN_PROGRESS')`, us(workerTTL))
	return n, refs, err
}

// QueueStats implements Jobs.
func (s *PGJobs) QueueStats(ctx context.Context, endpointID string, workerWindow, stopGrace time.Duration) (QueueStats, error) {
	var q QueueStats
	err := s.pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE state = 'IN_QUEUE'),
	count(*) FILTER (WHERE state = 'IN_QUEUE' AND NOT low_priority),
 count(*) FILTER (WHERE state = 'IN_PROGRESS'),
	count(*) FILTER (WHERE state = 'COMPLETED'),
	count(*) FILTER (WHERE state = 'FAILED'),
	count(*) FILTER (WHERE state = 'CANCELLED'),
	count(*) FILTER (WHERE state = 'TIMED_OUT'),
	count(*) FILTER (WHERE retries > 0),
	min(created_at) FILTER (WHERE state = 'IN_QUEUE')
FROM serverless_jobs WHERE endpoint_id = $1`, endpointID).Scan(
		&q.InQueue, &q.ScalingQueue, &q.InProgress, &q.Completed, &q.Failed, &q.Cancelled, &q.TimedOut, &q.Retried, &q.OldestQueuedAt)
	if err != nil {
		return q, err
	}
	rows, err := s.pool.Query(ctx, `
SELECT w.worker_id, w.first_seen, w.last_seen, coalesce(w.last_busy, w.first_seen),
	EXISTS (SELECT 1 FROM serverless_jobs j WHERE j.endpoint_id = w.endpoint_id
		AND j.worker_id = w.worker_id AND j.state = 'IN_PROGRESS') AS leased,
	cardinality(w.reported_jobs) > 0,
	w.draining, w.refresh_requested,
	EXISTS (SELECT 1 FROM serverless_jobs j WHERE j.endpoint_id = w.endpoint_id
		AND j.worker_id = w.worker_id AND j.lease_token::text = ANY (w.reported_jobs)
		AND j.state IN ('CANCELLED', 'TIMED_OUT')
		AND j.completed_at < now() - $3 `+usInterval+`) AS stuck,
	w.sdk_version
FROM serverless_workers w
WHERE w.endpoint_id = $1 AND w.last_seen > now() - $2 `+usInterval+`
ORDER BY w.worker_id`, endpointID, us(workerWindow), us(stopGrace))
	if err != nil {
		return q, err
	}
	q.Workers, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (WorkerInfo, error) {
		var w WorkerInfo
		var leased, reported bool
		err := r.Scan(&w.ID, &w.FirstSeen, &w.LastSeen, &w.IdleSince, &leased, &reported,
			&w.Draining, &w.RefreshRequested, &w.Stuck, &w.SDKVersion)
		w.Busy = leased || reported
		return w, err
	})
	return q, err
}

// DrainWorker implements Jobs.
func (s *PGJobs) DrainWorker(ctx context.Context, endpointID, workerID string) (bool, error) {
	drained := false
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		// Lock (or create) the worker row first: Lease holds the same lock
		// while it hands out jobs, so the check below sees every lease.
		if _, err := tx.Exec(ctx, `
INSERT INTO serverless_workers (endpoint_id, worker_id) VALUES ($1, $2)
ON CONFLICT (endpoint_id, worker_id) DO UPDATE SET worker_id = EXCLUDED.worker_id`, endpointID, workerID); err != nil {
			return err
		}
		var busy bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM serverless_jobs
WHERE endpoint_id = $1 AND worker_id = $2 AND state = 'IN_PROGRESS') OR EXISTS (SELECT 1 FROM serverless_workers WHERE endpoint_id=$1 AND worker_id=$2 AND cardinality(reported_jobs)>0)`, endpointID, workerID).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return nil
		}
		drained = true
		_, err := tx.Exec(ctx, `UPDATE serverless_workers SET draining = true
WHERE endpoint_id = $1 AND worker_id = $2`, endpointID, workerID)
		return err
	})
	return drained, err
}

// ClaimWebhooks implements Jobs.
func (s *PGJobs) ClaimWebhooks(ctx context.Context, limit int, claimFor time.Duration) ([]WebhookDelivery, error) {
	rows, err := s.pool.Query(ctx, `
WITH x AS MATERIALIZED (SELECT endpoint_id, id FROM serverless_jobs
 WHERE webhook_state = 'pending' AND webhook_next_at <= now()
 ORDER BY webhook_next_at LIMIT $1 FOR UPDATE SKIP LOCKED)
UPDATE serverless_jobs j SET webhook_attempts = j.webhook_attempts + 1, webhook_claim_token = gen_random_uuid(),
 webhook_next_at = now() + $2 `+usInterval+`
FROM x
WHERE j.endpoint_id = x.endpoint_id AND j.id = x.id
RETURNING `+prefixed("j.", jobColumns)+`, j.webhook_attempts, j.webhook_claim_token::text`, limit, us(claimFor))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (WebhookDelivery, error) {
		var d WebhookDelivery
		var state string
		var execUS, ttlUS int64
		j := &d.Job
		err := r.Scan(&j.EndpointID, &j.ID, &j.Tenant, &state, &j.Input, &j.InputRef,
			&j.Output, &j.OutputRef, &j.Error, &j.Attempts, &j.MaxAttempts, &j.Retries,
			&j.WorkerID, &j.LeaseUntil, &j.CancelRequested, &execUS, &ttlUS,
			&j.QueueDeadline, &j.LowPriority, &j.WebhookURL,
			&j.CreatedAt, &j.StartedAt, &j.CompletedAt, &j.ExpiresAt, &j.LeaseToken, &d.Attempts, &d.ClaimToken)
		j.State = JobState(state)
		j.ExecutionTimeout = time.Duration(execUS) * time.Microsecond
		j.TTL = time.Duration(ttlUS) * time.Microsecond
		return d, err
	})
}

// FinishWebhook implements Jobs.
func (s *PGJobs) FinishWebhook(ctx context.Context, endpointID, jobID, claimToken string, delivered bool, retryAfter time.Duration) error {
	var err error
	switch {
	case delivered:
		_, err = s.pool.Exec(ctx, `UPDATE serverless_jobs SET webhook_state = 'delivered', webhook_next_at = NULL
WHERE endpoint_id = $1 AND id = $2::uuid AND webhook_state = 'pending' AND webhook_claim_token::text=$3`, endpointID, jobID, claimToken)
	case retryAfter <= 0:
		_, err = s.pool.Exec(ctx, `UPDATE serverless_jobs SET webhook_state = 'failed', webhook_next_at = NULL
WHERE endpoint_id = $1 AND id = $2::uuid AND webhook_state = 'pending' AND webhook_claim_token::text=$3`, endpointID, jobID, claimToken)
	default:
		_, err = s.pool.Exec(ctx, `UPDATE serverless_jobs SET webhook_next_at = now() + $3 `+usInterval+`
WHERE endpoint_id = $1 AND id = $2::uuid AND webhook_state = 'pending' AND webhook_claim_token::text=$4`, endpointID, jobID, us(retryAfter), claimToken)
	}
	return err
}

// Listen implements Jobs.
func (s *PGJobs) Listen(ctx context.Context, fn func(payload string)) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+NotifyChannelServerless); err != nil {
		return err
	}
	defer func() {
		// The connection returns to the pool; stop listening on it.
		_, _ = conn.Exec(context.WithoutCancel(ctx), "UNLISTEN *")
	}()
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		fn(n.Payload)
	}
}

// GetByLease maps the opaque SDK attempt id to the stable client job id.
func (s *PGJobs) GetByLease(ctx context.Context, endpointID, workerID, token string) (Job, error) {
	if !validJobID(token) {
		return Job{}, ErrNotFound
	}
	return scanJob(s.pool.QueryRow(ctx, `SELECT `+jobColumns+` FROM serverless_jobs WHERE endpoint_id=$1 AND worker_id=$2 AND lease_token=$3::uuid`, endpointID, workerID, token))
}
