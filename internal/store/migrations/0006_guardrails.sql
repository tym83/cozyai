-- Runtime only. Policy remains in Kubernetes; plaintext is never persisted.
CREATE TABLE content_log_keys (
  system_uid text PRIMARY KEY,
  tenant text NOT NULL,
  system_name text NOT NULL,
  key_name text NOT NULL UNIQUE,
  destroyed boolean NOT NULL DEFAULT false
);
CREATE TABLE content_logs (
  id uuid PRIMARY KEY,
  system_uid text NOT NULL REFERENCES content_log_keys(system_uid),
  phase text NOT NULL,
  mode text NOT NULL CHECK (mode IN ('hashed','encrypted-full')),
  payload text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL
);
CREATE INDEX content_logs_retention ON content_logs(expires_at);
CREATE TABLE guardrail_audit_outbox (
  id uuid PRIMARY KEY,
  event jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  delivered_at timestamptz
);
CREATE INDEX guardrail_audit_pending ON guardrail_audit_outbox(created_at) WHERE delivered_at IS NULL;
