-- 0003_meter: runtime state of metering, limits and prepaid (DESIGN §9).
-- Expand-only: new nullable or defaulted columns and new tables.

-- How far an interval has been charged to the ledger. Charges are
-- cumulative: charged_amount is the rounded price of [start_at,
-- charged_until), so the sum of the ledger entries of an interval always
-- equals the rounded price of the whole interval.
ALTER TABLE usage_intervals
    ADD COLUMN charged_until  timestamptz,
    ADD COLUMN charged_amount numeric(24, 9) NOT NULL DEFAULT 0,
    ADD COLUMN rate_card      text NOT NULL DEFAULT '';
CREATE INDEX usage_intervals_unsettled ON usage_intervals (id)
    WHERE billable AND (end_at IS NULL OR charged_until IS DISTINCT FROM end_at);

-- The evaluated UsagePolicy state of a tenant. The gateway, the serverless
-- API and the sandbox API refuse new work when state is Blocked or
-- Suspended; workloads_stopped records that the suspension annotation was
-- written, so that resume runs in reverse order.
CREATE TABLE tenant_usage_state (
    tenant            text PRIMARY KEY,
    state             text NOT NULL CHECK (state IN ('OK', 'Warning', 'Blocked', 'Suspended')),
    active_threshold  text NOT NULL DEFAULT '',
    workloads_stopped boolean NOT NULL DEFAULT false,
    since             timestamptz NOT NULL,
    updated_at        timestamptz NOT NULL DEFAULT now()
);

-- Closed billing periods. The report is frozen at closing; usage that
-- arrives later is charged as an adjustment in the open period.
CREATE TABLE closed_periods (
    tenant       text NOT NULL,
    period_start timestamptz NOT NULL,
    period_end   timestamptz NOT NULL,
    report       jsonb NOT NULL,
    closed_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant, period_start),
    CHECK (period_end > period_start)
);

-- Lifecycle observations of billable objects from the Kubernetes API
-- (pod creation and deletion, kubelet Started and Killing events), recorded
-- by the meter agents as the independent source of the daily
-- reconciliation (DESIGN §9.3).
CREATE TABLE lifecycle_events (
    workload_cluster text NOT NULL,
    object_uid       text NOT NULL,
    reason           text NOT NULL,
    at               timestamptz NOT NULL,
    namespace        text NOT NULL DEFAULT '',
    name             text NOT NULL DEFAULT '',
    product          text NOT NULL DEFAULT '',
    received_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workload_cluster, object_uid, reason, at)
);
CREATE INDEX lifecycle_events_time ON lifecycle_events (workload_cluster, at);

CREATE TABLE reconciliation_reports (
    id               bigserial PRIMARY KEY,
    workload_cluster text NOT NULL,
    window_start     timestamptz NOT NULL,
    window_end       timestamptz NOT NULL,
    report           jsonb NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX reconciliation_reports_cluster ON reconciliation_reports (workload_cluster, window_end);
