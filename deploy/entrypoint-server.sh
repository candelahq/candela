#!/bin/sh
# Candela server entrypoint — Go backend only.
# Uses a pre-mounted CANDELA_CONFIG when present and readable; otherwise
# generates config.yaml from environment variables into writable /tmp (safe
# under readOnlyRootFilesystem: true).
# This avoids baking secrets into the container image.

set -e

if [ -n "${CANDELA_CONFIG:-}" ] && [ -r "$CANDELA_CONFIG" ]; then
  echo "Starting Candela server with mounted config: $CANDELA_CONFIG"
  exec /usr/local/bin/candela-server --config "$CANDELA_CONFIG" "$@"
fi

# ── Generate config from environment variables ──
CONFIG_PATH="${CANDELA_GENERATED_CONFIG:-/tmp/candela-config.yaml}"
mkdir -p "$(dirname "$CONFIG_PATH")"

cat > "$CONFIG_PATH" <<EOF
server:
  host: "0.0.0.0"
  port: 8181
  admin_addr: "${CANDELA_ADMIN_ADDR:-}"

storage:
  backend: "${CANDELA_STORAGE_BACKEND:-duckdb}"
  bigquery:
    project_id: "${CANDELA_BQ_PROJECT:-}"
    dataset: "${CANDELA_BQ_DATASET:-candela}"
    table: "spans"
    location: "${CANDELA_BQ_LOCATION:-US}"
  postgres:
    dsn: "${CANDELA_POSTGRES_DSN:-}"
    max_conns: ${CANDELA_POSTGRES_MAX_CONNS:-8}
    retention_days: ${CANDELA_POSTGRES_RETENTION_DAYS:-7}
    include_content: ${CANDELA_PROXY_INCLUDE_CONTENT:-false}
  doris:
    fe_url: "${CANDELA_DORIS_FE_URL:-}"
    reader_dsn: "${CANDELA_DORIS_READER_DSN:-}"
    database: "${CANDELA_DORIS_DATABASE:-candela}"
    table: "${CANDELA_DORIS_TABLE:-llm_spans}"
    username: "${CANDELA_DORIS_USERNAME:-}"
    password: "${CANDELA_DORIS_PASSWORD:-}"
    allowed_be_host_pattern: "${CANDELA_DORIS_ALLOWED_BE_HOST_PATTERN:-}"
    hot_window_days: ${CANDELA_DORIS_HOT_WINDOW_DAYS:-7}

proxy:
  enabled: ${CANDELA_PROXY_ENABLED:-false}
  include_content: ${CANDELA_PROXY_INCLUDE_CONTENT:-false}
  project_id: "default"
  vertex_ai:
    project_id: "${CANDELA_VERTEX_PROJECT:-}"
    region: "${CANDELA_VERTEX_REGION:-us-east5}"
    strict_residency: ${CANDELA_VERTEX_STRICT_RESIDENCY:-false}
    anthropic:
      caching_mode: "${CANDELA_CACHING_MODE:-auto}"
      cache_ttl: "${CANDELA_CACHE_TTL:-}"
    provider_overrides:
      mistral:
        region: "${CANDELA_MISTRAL_REGION:-us-central1}"
      deepseek-v3:
        region: "${CANDELA_DEEPSEEK_V3_REGION:-global}"
      qwen:
        region: "${CANDELA_QWEN_REGION:-us-south1}"
      zai:
        region: "${CANDELA_ZAI_REGION:-global}"
      meta:
        region: "${CANDELA_META_REGION:-us-east5}"
      xai:
        region: "${CANDELA_XAI_REGION:-global}"
  providers:
    - openai
    - google
    - anthropic
    - anthropic-vertex
    - anthropic-direct
    - anthropic-bedrock
    - gemini-oai
    - gemini-vertex
    - mistral
    - deepseek
    - deepseek-v3
    - qwen
    - zai
    - meta
    - xai

catalog:
  backend: "${CANDELA_CATALOG_BACKEND:-config}"

cors:
  allowed_origins: []

auth:
  dev_mode: ${CANDELA_DEV_MODE:-false}
  auto_provision_users: ${CANDELA_AUTO_PROVISION_USERS:-false}
  default_user_daily_budget_usd: ${CANDELA_DEFAULT_USER_DAILY_BUDGET_USD:-0}
  admin_role_claim: "${CANDELA_ADMIN_ROLE_CLAIM:-}"
  admin_role_value: "${CANDELA_ADMIN_ROLE_VALUE:-}"
  allowed_service_accounts:
    - "${CANDELA_SERVICE_ACCOUNT:-}"
  bff:
    enabled: ${CANDELA_BFF_ENABLED:-false}
    issuer: "${OIDC_ISSUER:-}"
    client_id: "${OIDC_CLIENT_ID:-}"
    client_key_file: "${OIDC_CLIENT_KEY_FILE:-}"
    redirect_url: "${OIDC_REDIRECT_URL:-}"
    post_logout_url: "${OIDC_POST_LOGOUT_URL:-}"

firestore:
  enabled: ${CANDELA_FIRESTORE_ENABLED:-true}
  project_id: "${CANDELA_FIRESTORE_PROJECT:-}"
  database_id: "${CANDELA_FIRESTORE_DATABASE:-candela}"

user_store:
  backend: "${CANDELA_USER_BACKEND:-}"

project_store:
  backend: "${CANDELA_PROJECT_BACKEND:-}"

worker:
  batch_size: 100
  flush_interval: "2s"

users:
  default_daily_budget_usd: ${CANDELA_DEFAULT_DAILY_BUDGET:-5.00}

service_accounts:
  strict_budget: ${CANDELA_STRICT_SA_BUDGET:-false}

sinks:
  otlp:
    enabled: ${CANDELA_OTLP_ENABLED:-false}
    include_content: ${CANDELA_OTLP_INCLUDE_CONTENT:-false}
EOF

export CANDELA_CONFIG="$CONFIG_PATH"

echo "Starting Candela server on :${PORT:-8181}..."
exec /usr/local/bin/candela-server "$@"
