-- 0002_gateway_batches: files and batches of the OpenAI-compatible batch API
-- (DESIGN §4.4). Written only by the gateway. Batch requests run as jobs of
-- the serverless queue (serverless_jobs, queue id "batch-<tenant hash>"); the
-- tables below hold the batch envelope, per-request results and file bytes.
-- File content is runtime data uploaded by clients, not configuration.

CREATE TABLE gateway_files (
    id          text PRIMARY KEY,
    tenant      text NOT NULL,
    key_id      text NOT NULL DEFAULT '',
    purpose     text NOT NULL CHECK (purpose IN ('batch', 'batch_output', 'batch_errors')),
    filename    text NOT NULL,
    bytes       bigint NOT NULL CHECK (bytes >= 0),
    sha256      text NOT NULL,
    -- Content lives inline (small installs, tests) or in the S3 bucket of the
    -- gateway under ref; exactly one of them is set.
    content     bytea,
    ref         text,
    created_at  timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz,
    deleted_at  timestamptz,
    CHECK (num_nonnulls(content, ref) = 1)
);
CREATE INDEX gateway_files_tenant ON gateway_files (tenant, created_at) WHERE deleted_at IS NULL;

CREATE TABLE gateway_batches (
    id                text PRIMARY KEY,
    tenant            text NOT NULL,
    key_id            text NOT NULL DEFAULT '',
    -- attribution is the usage.Attribution of the creating identity; batch
    -- usage events carry it.
    attribution       jsonb NOT NULL DEFAULT '{}',
    endpoint          text NOT NULL CHECK (endpoint IN ('/v1/chat/completions', '/v1/completions', '/v1/embeddings', '/v1/responses')),
    input_file_id     text NOT NULL REFERENCES gateway_files (id),
    completion_window text NOT NULL DEFAULT '24h',
    queue_id          text NOT NULL,
    status            text NOT NULL CHECK (status IN ('validating', 'failed', 'in_progress', 'finalizing', 'completed', 'expired', 'cancelling', 'cancelled')),
    total             integer NOT NULL DEFAULT 0 CHECK (total >= 0),
    completed         integer NOT NULL DEFAULT 0 CHECK (completed >= 0),
    failed            integer NOT NULL DEFAULT 0 CHECK (failed >= 0),
    output_file_id    text REFERENCES gateway_files (id),
    error_file_id     text REFERENCES gateway_files (id),
    errors            jsonb,
    metadata          jsonb NOT NULL DEFAULT '{}',
    created_at        timestamptz NOT NULL DEFAULT now(),
    in_progress_at    timestamptz,
    finalizing_at     timestamptz,
    completed_at      timestamptz,
    failed_at         timestamptz,
    cancelling_at     timestamptz,
    cancelled_at      timestamptz,
    expires_at        timestamptz NOT NULL,
    CHECK (completed + failed <= total)
);
CREATE INDEX gateway_batches_tenant ON gateway_batches (tenant, created_at);
CREATE INDEX gateway_batches_open ON gateway_batches (status) WHERE status IN ('in_progress', 'finalizing', 'cancelling');

-- One row per finished batch request, so that output files can be assembled
-- in input order and a replayed job result is recorded once.
CREATE TABLE gateway_batch_results (
    batch_id    text NOT NULL REFERENCES gateway_batches (id) ON DELETE CASCADE,
    line        integer NOT NULL CHECK (line >= 0),
    custom_id   text NOT NULL,
    status_code integer NOT NULL,
    body        jsonb,
    error       jsonb,
    request_id  text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (batch_id, line)
);
