-- 0001_init: the platform database (DESIGN §4.4, §4.5, §9).
-- Table ownership (who writes) is documented in docs/contracts.md. Money is
-- NUMERIC(24,9), never floating point. Timestamps are timestamptz in UTC.

-- API keys. Only an HMAC-SHA-256 of the key is stored; the HMAC secret lives
-- in OpenBao or the cozy-ai Secret and is versioned by hmac_key_id so that it
-- can be rotated (lookups try the current and the previous version).
CREATE TABLE api_keys (
    id              uuid PRIMARY KEY,
    -- prefix is the public, non-secret start of the key shown in UIs.
    prefix          text NOT NULL UNIQUE,
    hmac            bytea NOT NULL UNIQUE,
    hmac_key_id     text NOT NULL,
    name            text NOT NULL DEFAULT '',
    owner_kind      text NOT NULL CHECK (owner_kind IN ('user', 'service')),
    owner           text NOT NULL,
    tenant          text NOT NULL,
    org             text NOT NULL DEFAULT '',
    tier            text NOT NULL DEFAULT '',
    project         text NOT NULL DEFAULT '',
    component       text NOT NULL DEFAULT '',
    aisystem        text NOT NULL DEFAULT '',
    -- Empty allowed_models means every model visible to the tenant.
    allowed_models  text[] NOT NULL DEFAULT '{}',
    rpm_limit       integer CHECK (rpm_limit > 0),
    tpm_limit       bigint CHECK (tpm_limit > 0),
    max_concurrency integer CHECK (max_concurrency > 0),
    budget          numeric(24, 9) CHECK (budget >= 0),
    budget_period   text CHECK (budget_period IN ('day', 'month', 'total')),
    -- Empty allowed_cidrs means any source address.
    allowed_cidrs   cidr[] NOT NULL DEFAULT '{}',
    expires_at      timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    revoked_at      timestamptz,
    -- source 'api' keys live only here (exportable as APIKey manifests
    -- without material); source 'gitops' rows are projections of an APIKey
    -- object (k8s_ref = "<namespace>/<name>/<uid>") and are written only by
    -- the controller.
    source          text NOT NULL DEFAULT 'api' CHECK (source IN ('api', 'gitops')),
    k8s_ref         text UNIQUE,
    CHECK ((budget IS NULL) = (budget_period IS NULL)),
    CHECK ((source = 'gitops') = (k8s_ref IS NOT NULL))
);
CREATE INDEX api_keys_tenant ON api_keys (tenant) WHERE revoked_at IS NULL;

-- Every change to api_keys notifies channel cozyai_api_keys with the key id;
-- gateway replicas LISTEN and refresh that key, plus a full resync every 30s.
CREATE FUNCTION cozyai_notify_api_key() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('cozyai_api_keys', COALESCE(NEW.id, OLD.id)::text);
    RETURN NULL;
END $$;
CREATE TRIGGER api_keys_notify AFTER INSERT OR UPDATE OR DELETE ON api_keys
    FOR EACH ROW EXECUTE FUNCTION cozyai_notify_api_key();

-- Token usage, one row per gateway request that reached a model. Inserted in
-- batches from the gateway journal with ON CONFLICT (request_id) DO NOTHING.
CREATE TABLE usage_events (
    request_id          text PRIMARY KEY,
    tenant              text NOT NULL,
    org                 text NOT NULL DEFAULT '',
    tier                text NOT NULL DEFAULT '',
    project             text NOT NULL DEFAULT '',
    component           text NOT NULL DEFAULT '',
    user_id             text NOT NULL DEFAULT '',
    aisystem            text NOT NULL DEFAULT '',
    key_id              text NOT NULL DEFAULT '',
    model               text NOT NULL,
    revision            text NOT NULL DEFAULT '',
    endpoint            text NOT NULL,
    route               text NOT NULL,
    input_tokens        bigint NOT NULL CHECK (input_tokens >= 0),
    output_tokens       bigint NOT NULL CHECK (output_tokens >= 0),
    cached_input_tokens bigint NOT NULL DEFAULT 0 CHECK (cached_input_tokens >= 0 AND cached_input_tokens <= input_tokens),
    estimated           boolean NOT NULL DEFAULT false,
    batch               boolean NOT NULL DEFAULT false,
    status_code         integer NOT NULL,
    started_at          timestamptz NOT NULL,
    finished_at         timestamptz NOT NULL,
    gateway             text NOT NULL DEFAULT '',
    inserted_at         timestamptz NOT NULL DEFAULT now(),
    CHECK (finished_at >= started_at)
);
CREATE INDEX usage_events_tenant_time ON usage_events (tenant, finished_at);
CREATE INDEX usage_events_inserted ON usage_events (inserted_at, request_id);

-- Billable intervals. id is "<podUID>/<restartCount>" (or "<uid>/0").
-- Writers upsert by id; a closed interval (end_at set) is never reopened.
CREATE TABLE usage_intervals (
    id               text PRIMARY KEY,
    sequence         bigint NOT NULL DEFAULT 0,
    product          text NOT NULL CHECK (product IN ('gpu-pod', 'serverless-worker', 'inference-endpoint', 'sandbox', 'sandbox-warm', 'vm', 'warm-node', 'volume')),
    tenant           text NOT NULL,
    org              text NOT NULL DEFAULT '',
    tier             text NOT NULL DEFAULT '',
    project          text NOT NULL DEFAULT '',
    component        text NOT NULL DEFAULT '',
    user_id          text NOT NULL DEFAULT '',
    aisystem         text NOT NULL DEFAULT '',
    workload_cluster text NOT NULL,
    namespace        text NOT NULL DEFAULT '',
    object_kind      text NOT NULL DEFAULT '',
    object_name      text NOT NULL DEFAULT '',
    object_uid       text NOT NULL DEFAULT '',
    resource_class   text NOT NULL DEFAULT '',
    gpu_class        text NOT NULL DEFAULT '',
    gpu_count        integer NOT NULL DEFAULT 0 CHECK (gpu_count >= 0),
    cpu_millis       bigint NOT NULL DEFAULT 0 CHECK (cpu_millis >= 0),
    memory_bytes     bigint NOT NULL DEFAULT 0 CHECK (memory_bytes >= 0),
    storage_bytes    bigint NOT NULL DEFAULT 0 CHECK (storage_bytes >= 0),
    capacity_class   text NOT NULL CHECK (capacity_class IN ('on-demand', 'interruptible', 'reserve')),
    template_id      text NOT NULL DEFAULT '',
    template_version text NOT NULL DEFAULT '',
    start_at         timestamptz NOT NULL,
    end_at           timestamptz,
    end_source       text CHECK (end_source IN ('container-terminated', 'pod-deleted', 'finalizer-timeout', 'node-lost', 'reconciled', 'object-deleted')),
    checkpoint_at    timestamptz NOT NULL,
    billable         boolean NOT NULL DEFAULT true,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    CHECK ((end_at IS NULL) = (end_source IS NULL)),
    CHECK (end_at IS NULL OR end_at >= start_at),
    CHECK (checkpoint_at >= start_at),
    CHECK (gpu_count = 0 OR gpu_class <> '')
);
CREATE INDEX usage_intervals_open ON usage_intervals (workload_cluster, checkpoint_at) WHERE end_at IS NULL;
CREATE INDEX usage_intervals_tenant_time ON usage_intervals (tenant, start_at);
CREATE INDEX usage_intervals_updated ON usage_intervals (updated_at, id);

-- Serverless jobs, list-partitioned by endpoint so that one tenant's backlog
-- does not slow another's dequeue. The serverless API creates the partition
-- with cozyai_ensure_job_partition() when an endpoint is registered, before
-- accepting jobs; the default partition only catches stragglers.
CREATE TABLE serverless_jobs (
    endpoint_id      text NOT NULL,
    id               uuid NOT NULL,
    tenant           text NOT NULL,
    state            text NOT NULL DEFAULT 'IN_QUEUE' CHECK (state IN ('IN_QUEUE', 'IN_PROGRESS', 'COMPLETED', 'FAILED', 'CANCELLED', 'TIMED_OUT')),
    -- Inputs and outputs up to 1 MiB are inline; larger ones are S3 refs.
    input            jsonb,
    input_ref        text,
    output           jsonb,
    output_ref       text,
    error            text,
    attempts         integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    max_attempts     integer NOT NULL CHECK (max_attempts > 0),
    worker_id        text,
    lease_until      timestamptz,
    cancel_requested boolean NOT NULL DEFAULT false,
    execution_timeout interval NOT NULL,
    ttl              interval NOT NULL,
    webhook_url      text,
    webhook_state    text CHECK (webhook_state IN ('pending', 'delivered', 'failed')),
    webhook_attempts integer NOT NULL DEFAULT 0,
    webhook_next_at  timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),
    started_at       timestamptz,
    completed_at     timestamptz,
    expires_at       timestamptz,
    PRIMARY KEY (endpoint_id, id),
    CHECK (num_nonnulls(input, input_ref) = 1),
    CHECK (num_nonnulls(output, output_ref) <= 1),
    CHECK ((state = 'IN_PROGRESS') = (lease_until IS NOT NULL)),
    CHECK ((webhook_url IS NULL) = (webhook_state IS NULL))
) PARTITION BY LIST (endpoint_id);
CREATE TABLE serverless_jobs_default PARTITION OF serverless_jobs DEFAULT;
CREATE INDEX serverless_jobs_queue ON serverless_jobs (endpoint_id, created_at) WHERE state = 'IN_QUEUE';
CREATE INDEX serverless_jobs_leases ON serverless_jobs (lease_until) WHERE state = 'IN_PROGRESS';
CREATE INDEX serverless_jobs_tenant_open ON serverless_jobs (tenant) WHERE state IN ('IN_QUEUE', 'IN_PROGRESS');
CREATE INDEX serverless_jobs_expiry ON serverless_jobs (expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX serverless_jobs_webhooks ON serverless_jobs (webhook_next_at) WHERE webhook_state = 'pending';

-- Partition names are derived from a hash so that any endpoint id is safe.
CREATE FUNCTION cozyai_ensure_job_partition(endpoint text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    part text := 'serverless_jobs_' || substr(md5(endpoint), 1, 16);
BEGIN
    IF to_regclass(part) IS NULL THEN
        EXECUTE format('CREATE TABLE %I PARTITION OF serverless_jobs FOR VALUES IN (%L)', part, endpoint);
    END IF;
    RETURN part;
END $$;

-- Streamed partial outputs of a job (/stream), ordered by seq.
CREATE TABLE serverless_job_stream (
    endpoint_id text NOT NULL,
    job_id      uuid NOT NULL,
    seq         integer NOT NULL,
    data        jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (endpoint_id, job_id, seq),
    FOREIGN KEY (endpoint_id, job_id) REFERENCES serverless_jobs (endpoint_id, id) ON DELETE CASCADE
);

-- Prepaid balances. Written only by the meter (charges) and by the balance
-- API on behalf of external billing (top-ups, adjustments).
CREATE TABLE balances (
    tenant       text PRIMARY KEY,
    currency     text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    balance      numeric(24, 9) NOT NULL DEFAULT 0,
    credit_limit numeric(24, 9) NOT NULL DEFAULT 0 CHECK (credit_limit >= 0),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

-- Append-only ledger of balance changes. The idempotency key comes from the
-- caller (external billing) or is derived by the meter
-- ("charge/<interval id>/<period end>", "charge/tokens/<request id>").
CREATE TABLE balance_updates (
    idempotency_key text PRIMARY KEY,
    tenant          text NOT NULL REFERENCES balances (tenant),
    kind            text NOT NULL CHECK (kind IN ('topup', 'adjustment', 'refund', 'charge')),
    amount          numeric(24, 9) NOT NULL,
    currency        text NOT NULL,
    source          text NOT NULL,
    reference       text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    CHECK (kind <> 'charge' OR amount <= 0),
    CHECK (kind <> 'topup' OR amount > 0)
);
CREATE INDEX balance_updates_tenant_time ON balance_updates (tenant, created_at);

-- Export progress per consumer and stream. Consumers read rows with
-- (inserted_at|updated_at, id) greater than the watermark, in that order.
CREATE TABLE export_watermarks (
    consumer   text NOT NULL,
    stream     text NOT NULL CHECK (stream IN ('tokens', 'intervals', 'balance')),
    watermark  timestamptz NOT NULL,
    last_id    text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (consumer, stream)
);
