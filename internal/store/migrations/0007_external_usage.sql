-- External-provider accounting snapshots and bounded budget history queries.
ALTER TABLE usage_events
 ADD COLUMN provider text NOT NULL DEFAULT '' CHECK (provider IN ('','azure','bedrock')),
 ADD COLUMN cache_write_input_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_input_tokens >= 0),
 ADD COLUMN uncertain boolean NOT NULL DEFAULT false,
 ADD COLUMN rate_card_series text NOT NULL DEFAULT '',
 ADD COLUMN rated_cost jsonb,
 ADD CONSTRAINT usage_cache_parts CHECK (cache_write_input_tokens <= input_tokens - cached_input_tokens),
 ADD CONSTRAINT usage_external_quote CHECK (provider = '' OR (rated_cost IS NOT NULL AND rate_card_series <> '' AND endpoint = 'external/' || provider)),
 ADD CONSTRAINT usage_uncertain_external CHECK (NOT uncertain OR (provider <> '' AND estimated));
CREATE TABLE external_usage_daily (
 tenant text NOT NULL,
 provider text NOT NULL CHECK (provider IN ('azure','bedrock')),
 currency text NOT NULL,
 day date NOT NULL,
 spent numeric(24,9) NOT NULL DEFAULT 0 CHECK (spent >= 0),
 held numeric(24,9) NOT NULL DEFAULT 0 CHECK (held >= 0),
 PRIMARY KEY (tenant,provider,currency,day)
);
