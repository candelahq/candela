-- Candela PostgreSQL schema (001_init.sql)

CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY,
    email TEXT UNIQUE NOT NULL,
    display_name TEXT,
    role TEXT NOT NULL DEFAULT 'developer',
    status TEXT NOT NULL DEFAULT 'provisioned',
    access_tags JSONB NOT NULL DEFAULT '[]'::jsonb,
    rate_limit INTEGER,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ,
    last_active_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_users_email ON users (email);
CREATE INDEX IF NOT EXISTS idx_users_status ON users (status);

CREATE TABLE IF NOT EXISTS budgets (
    user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    limit_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    period_type TEXT NOT NULL DEFAULT 'daily',
    soft_blocked BOOLEAN NOT NULL DEFAULT FALSE,
    soft_blocked_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS daily_spend (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    period_key TEXT NOT NULL,
    limit_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    spent_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    tokens_used BIGINT NOT NULL DEFAULT 0,
    all_tokens_used BIGINT NOT NULL DEFAULT 0,
    period_type TEXT NOT NULL DEFAULT 'daily',
    period_start TIMESTAMPTZ,
    period_end TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, period_key)
);
CREATE INDEX IF NOT EXISTS idx_daily_spend_period ON daily_spend (user_id, period_key);

CREATE TABLE IF NOT EXISTS grants (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    amount_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    spent_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    reason TEXT NOT NULL DEFAULT '',
    granted_by TEXT NOT NULL DEFAULT '',
    starts_at TIMESTAMPTZ,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_grants_user_expiry ON grants (user_id, expires_at);

CREATE TABLE IF NOT EXISTS model_limits (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    model_prefix TEXT NOT NULL,
    max_daily_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, model_prefix)
);

CREATE TABLE IF NOT EXISTS task_budgets (
    task_id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL DEFAULT '',
    limit_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    spent_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS rate_limits (
    window_key TEXT PRIMARY KEY,
    request_count INTEGER NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS audit_logs (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    actor_email TEXT NOT NULL DEFAULT '',
    action TEXT NOT NULL,
    details TEXT NOT NULL DEFAULT '',
    timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_audit_logs_user_ts ON audit_logs (user_id, timestamp DESC);

CREATE TABLE IF NOT EXISTS global_audit_logs (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    actor_email TEXT NOT NULL DEFAULT '',
    action TEXT NOT NULL,
    details TEXT NOT NULL DEFAULT '',
    timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_global_audit_logs_ts ON global_audit_logs (timestamp DESC);

CREATE TABLE IF NOT EXISTS catalog_models (
    provider TEXT NOT NULL,
    model_id TEXT NOT NULL,
    display_name TEXT NOT NULL DEFAULT '',
    input_per_million DOUBLE PRECISION NOT NULL DEFAULT 0,
    output_per_million DOUBLE PRECISION NOT NULL DEFAULT 0,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    category TEXT NOT NULL DEFAULT '',
    context_window BIGINT NOT NULL DEFAULT 0,
    input_per_million_high DOUBLE PRECISION NOT NULL DEFAULT 0,
    output_per_million_high DOUBLE PRECISION NOT NULL DEFAULT 0,
    tier_threshold_tokens BIGINT NOT NULL DEFAULT 0,
    aliases JSONB NOT NULL DEFAULT '[]'::jsonb,
    allowed_tenants JSONB NOT NULL DEFAULT '[]'::jsonb,
    discount_percent DOUBLE PRECISION NOT NULL DEFAULT 0,
    provider_model_id TEXT NOT NULL DEFAULT '',
    region TEXT NOT NULL DEFAULT '',
    required_access JSONB NOT NULL DEFAULT '[]'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (provider, model_id)
);

CREATE TABLE IF NOT EXISTS projects (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    environment TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS api_keys (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    key_hash TEXT NOT NULL,
    key_prefix TEXT NOT NULL,
    active BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_api_keys_project ON api_keys (project_id);
CREATE INDEX IF NOT EXISTS idx_api_keys_prefix ON api_keys (key_prefix);

CREATE TABLE IF NOT EXISTS spend_outbox (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    task_id TEXT NOT NULL DEFAULT '',
    cost_usd DOUBLE PRECISION NOT NULL,
    tokens BIGINT NOT NULL,
    attempt_count INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    next_retry_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_spend_outbox_retry ON spend_outbox (next_retry_at, created_at);

CREATE TABLE IF NOT EXISTS sessions (
    id_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    email TEXT NOT NULL,
    role TEXT NOT NULL DEFAULT 'developer',
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions (expires_at);

CREATE TABLE IF NOT EXISTS doris_sync_cursor (
    id TEXT PRIMARY KEY,
    last_synced_start_time TIMESTAMPTZ NOT NULL,
    last_synced_span_id TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS spans (
    span_id TEXT NOT NULL,
    trace_id TEXT NOT NULL,
    parent_span_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    kind INTEGER NOT NULL DEFAULT 0,
    status INTEGER NOT NULL DEFAULT 0,
    status_message TEXT NOT NULL DEFAULT '',
    start_time TIMESTAMPTZ NOT NULL,
    end_time TIMESTAMPTZ NOT NULL,
    duration_ns BIGINT NOT NULL DEFAULT 0,
    project_id TEXT NOT NULL DEFAULT '',
    environment TEXT NOT NULL DEFAULT '',
    service_name TEXT NOT NULL DEFAULT '',
    gen_ai_model TEXT NOT NULL DEFAULT '',
    gen_ai_provider TEXT NOT NULL DEFAULT '',
    gen_ai_input_tokens BIGINT NOT NULL DEFAULT 0,
    gen_ai_output_tokens BIGINT NOT NULL DEFAULT 0,
    gen_ai_total_tokens BIGINT NOT NULL DEFAULT 0,
    gen_ai_cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    gen_ai_temperature DOUBLE PRECISION NOT NULL DEFAULT 0,
    gen_ai_max_tokens BIGINT NOT NULL DEFAULT 0,
    gen_ai_input_content TEXT NOT NULL DEFAULT '',
    gen_ai_output_content TEXT NOT NULL DEFAULT '',
    gen_ai_reasoning_content TEXT NOT NULL DEFAULT '',
    gen_ai_cache_read_tokens BIGINT NOT NULL DEFAULT 0,
    gen_ai_cache_creation_tokens BIGINT NOT NULL DEFAULT 0,
    gen_ai_prompt_tokens BIGINT NOT NULL DEFAULT 0,
    gen_ai_cache_cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    gen_ai_thinking_tokens BIGINT NOT NULL DEFAULT 0,
    gen_ai_input_rate DOUBLE PRECISION NOT NULL DEFAULT 0,
    gen_ai_output_rate DOUBLE PRECISION NOT NULL DEFAULT 0,
    gen_ai_discount_percent DOUBLE PRECISION NOT NULL DEFAULT 0,
    gen_ai_global_discount DOUBLE PRECISION NOT NULL DEFAULT 0,
    attributes JSONB NOT NULL DEFAULT '{}'::jsonb,
    labels JSONB NOT NULL DEFAULT '{}'::jsonb,
    user_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    tenant_id TEXT NOT NULL DEFAULT '',
    job_id TEXT NOT NULL DEFAULT '',
    trace_group TEXT NOT NULL DEFAULT ''
) PARTITION BY RANGE (start_time);

CREATE INDEX IF NOT EXISTS idx_spans_trace_id ON spans (trace_id, start_time);
CREATE INDEX IF NOT EXISTS idx_spans_span_id ON spans (span_id);
CREATE INDEX IF NOT EXISTS idx_spans_user_start ON spans (user_id, start_time DESC);
CREATE INDEX IF NOT EXISTS idx_spans_project_start ON spans (project_id, start_time DESC);
CREATE INDEX IF NOT EXISTS idx_spans_tenant_start ON spans (tenant_id, start_time DESC);
CREATE INDEX IF NOT EXISTS idx_spans_job_start ON spans (job_id, start_time DESC);
