-- 0002_serverless: endpoint registry, worker presence and the job columns the
-- RunPod-compatible serverless API needs (DESIGN §4.5, docs/runpod-compat.md).
-- Written only by the serverless API (docs/contracts.md section 4).

-- Projection of ServerlessEndpoint objects, registered by the controller
-- through the serverless internal API. The object is the source; the row is
-- rewritten from it on every reconcile.
CREATE TABLE serverless_endpoints (
    endpoint_id         text PRIMARY KEY,
    tenant              text NOT NULL,
    max_attempts        integer NOT NULL CHECK (max_attempts > 0),
    execution_timeout   interval NOT NULL,
    result_ttl          interval NOT NULL,
    -- Open-job limit of the tenant enforced on /run; 0 means the server
    -- default.
    queue_limit         integer NOT NULL DEFAULT 0 CHECK (queue_limit >= 0),
    -- '' (active), 'user' (spec.suspended) or 'usage' (UsagePolicy).
    suspended           text NOT NULL DEFAULT '' CHECK (suspended IN ('', 'user', 'usage')),
    -- HMAC-SHA-256 of the per-endpoint worker token. NULL refuses every worker.
    worker_token_hmac bytea,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX serverless_endpoints_tenant ON serverless_endpoints (tenant);

-- Workers seen through job-take or ping. draining is set by the scaler
-- through the drain call before it deletes a pod; a draining worker gets no
-- jobs, and the drain is refused while the worker holds a lease.
CREATE TABLE serverless_workers (
    endpoint_id       text NOT NULL,
    worker_id         text NOT NULL,
    first_seen        timestamptz NOT NULL DEFAULT now(),
    last_seen         timestamptz NOT NULL DEFAULT now(),
    -- Last time the worker took or finished a job; idle time starts here.
    last_busy         timestamptz,
    -- Job ids the worker reported in its last ping.
    reported_jobs     text[] NOT NULL DEFAULT '{}',
    sdk_version       text NOT NULL DEFAULT '',
    draining          boolean NOT NULL DEFAULT false,
    -- The worker returned stopPod (refresh_worker); the scaler replaces it.
    refresh_requested boolean NOT NULL DEFAULT false,
    PRIMARY KEY (endpoint_id, worker_id)
);
CREATE INDEX serverless_workers_seen ON serverless_workers (last_seen);

ALTER TABLE serverless_jobs
    -- Times /retry re-enqueued the job.
    ADD COLUMN lease_token uuid,
    ADD COLUMN webhook_claim_token uuid,
    ADD COLUMN retries integer NOT NULL DEFAULT 0 CHECK (retries >= 0),
    -- policy.ttl of the request: a job still queued at this time ends
    -- TIMED_OUT.
    ADD COLUMN queue_deadline timestamptz,
    ADD COLUMN low_priority boolean NOT NULL DEFAULT false,
    -- Last assigned stream chunk sequence and the last one /stream returned.
    ADD COLUMN stream_seq integer NOT NULL DEFAULT 0,
    ADD COLUMN stream_read integer NOT NULL DEFAULT 0,
    -- When the stop signal for a job that ended while a worker held it
    -- (CANCELLED, TIMED_OUT) was handed to that worker.
    ADD COLUMN stop_sent_at timestamptz;

-- Drops the partition of a deleted endpoint (its rows must be gone first).
CREATE FUNCTION cozyai_drop_job_partition(endpoint text) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    part text := 'serverless_jobs_' || substr(md5(endpoint), 1, 16);
BEGIN
    IF to_regclass(part) IS NOT NULL THEN
        EXECUTE format('ALTER TABLE serverless_jobs DETACH PARTITION %I', part);
        EXECUTE format('DROP TABLE %I', part);
    END IF;
END $$;

-- Dequeue order: normal before low-priority jobs, oldest first.
CREATE INDEX serverless_jobs_dequeue ON serverless_jobs (endpoint_id, low_priority, created_at) WHERE state = 'IN_QUEUE';
-- Jobs that ended while a worker held them, for the stop channel.
CREATE INDEX serverless_jobs_stop ON serverless_jobs (endpoint_id, worker_id) WHERE stop_sent_at IS NULL AND state IN ('CANCELLED', 'TIMED_OUT');

CREATE UNIQUE INDEX serverless_jobs_lease_token ON serverless_jobs(endpoint_id, lease_token);
