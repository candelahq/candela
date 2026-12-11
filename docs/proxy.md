# 🔀 LLM API Proxy

The Candela LLM Proxy is a transparent reverse proxy that adds instant observability, token metering, and cost calculation to any LLM application.

## 🚀 Quick Configuration

To use the proxy, update your LLM client's `base_url` (or `api_base`).

### 1. OpenAI
- **Endpoint**: `http://localhost:8181/proxy/openai/v1`
- **Upstream**: `https://api.openai.com`
- **Auth**: Standard `Authorization: Bearer sk-...` header.

### 2. Google Gemini (Native API)
- **Endpoint**: `http://localhost:8181/proxy/google/`
- **Upstream**:
  - Server (`candela-server` with `proxy.vertex_ai.project_id`): routes through the configured Vertex AI `proxy.vertex_ai.region` (`https://{REGION}-aiplatform.googleapis.com`, or `https://aiplatform.{REGION}.rep.googleapis.com` for `"us"` / `"eu"` multi-region). Requires `vertex_ai.project_id` and automatic GCP ADC OAuth2 tokens (`candela-server` disables `/proxy/google/` when `vertex_ai.project_id` is empty).
  - Local CLI API-key passthrough (`cmd/candela` with provider `gemini-direct`): routes directly to `https://generativelanguage.googleapis.com` using the client's API key (`?key=...`, no ADC required).
- **Auth**: Automatic GCP ADC via Vertex AI (`candela-server`), or client API key (`?key=...`) via `gemini-direct` in `cmd/candela`.

### 3. Gemini via OpenAI-Compatible API
For clients that speak OpenAI format (like **Zed**).
- **Endpoint**: `http://localhost:8181/proxy/gemini-oai/v1`
- **Upstream**:
  - Server (`candela-server` with `proxy.vertex_ai.project_id`): routes through Vertex AI's OpenAI-compatible endpoint in `proxy.vertex_ai.region` (`/v1/projects/{PROJECT}/locations/{REGION}/endpoints/openapi/chat/completions`).
  - Local CLI (`cmd/candela` with provider `google` or `gemini`): maps to `gemini-oai` (`https://generativelanguage.googleapis.com/v1beta/openai`).
- **Auth**: Automatic GCP ADC OAuth2 tokens (both `candela-server` and `cmd/candela` `google`/`gemini` mode require a configured GCP project and ADC; an API key alone does not enable `gemini-oai` — use `gemini-direct` above for native API-key passthrough).
- **Models**: `gemini-2.5-pro`, `gemini-2.5-flash`, etc.

### 4. Anthropic (via Vertex AI)
Candela routes Anthropic through **Google Cloud Vertex AI** with automatic format translation and auth.
- **Endpoint**: `http://localhost:8181/proxy/anthropic/v1`
- **Upstream**: `https://{REGION}-aiplatform.googleapis.com` (configurable)
- **Auth**: **Automatic** — Candela injects GCP credentials from Application Default Credentials (ADC).
- **Format**: Candela translates OpenAI Chat Completions ↔ Anthropic Messages format automatically.
- **Models**: `claude-sonnet-4-20250514`, `claude-opus-4-20250514`, `claude-3-5-sonnet-20241022`, etc.
- **Display**: Model names are cleaned for the UI (e.g., `claude-sonnet-4-20250514` → `claude-sonnet-4`).

---

## 🖥️ Zed Integration

Zed connects directly to `localhost` — no tunnel needed.

### Prerequisites

1. **Candela running locally**: `nix develop -c go run ./cmd/candela-server`
2. **GCP ADC** (for Anthropic/Claude): `candela auth login` (or `gcloud auth application-default login`)

### Setup

Add the following to your Zed settings (`~/.config/zed/settings.json`):

#### Anthropic (Claude via Vertex AI)

```json
{
  "language_models": {
    "openai": {
      "api_url": "http://localhost:8181/proxy/anthropic/v1",
      "available_models": [
        {
          "name": "claude-sonnet-4-20250514",
          "display_name": "Claude Sonnet 4 (via Candela)",
          "max_tokens": 64000
        },
        {
          "name": "claude-opus-4-20250514",
          "display_name": "Claude Opus 4 (via Candela)",
          "max_tokens": 32000
        }
      ]
    }
  },
  "agent": {
    "default_model": {
      "provider": "openai",
      "model": "claude-sonnet-4-20250514"
    }
  }
}
```

#### Gemini

```json
{
  "language_models": {
    "openai": {
      "api_url": "http://localhost:8181/proxy/gemini-oai/v1",
      "available_models": [
        {
          "name": "gemini-2.5-pro",
          "display_name": "Gemini 2.5 Pro (via Candela)",
          "max_tokens": 65536
        },
        {
          "name": "gemini-2.5-flash",
          "display_name": "Gemini 2.5 Flash (via Candela)",
          "max_tokens": 65536
        }
      ]
    }
  },
  "agent": {
    "default_model": {
      "provider": "openai",
      "model": "gemini-2.5-pro"
    }
  }
}
```

### Setting the API Key

Launch Zed with the API key environment variable:

```bash
# For Anthropic (via Candela — key is a placeholder, ADC handles real auth):
OPENAI_API_KEY=candela open -a Zed

# For Gemini:
OPENAI_API_KEY=your-gemini-api-key open -a Zed

# For OpenAI:
OPENAI_API_KEY=sk-... open -a Zed
```

### Anthropic Prerequisites

1. Run `candela auth login` (or `gcloud auth application-default login`)
2. Set `vertex_ai.project_id` in `config.yaml` to your GCP project
3. Enable the Vertex AI API and request Claude model access in Model Garden

### Verify

Send a message in Zed's Agent Panel (`Cmd+Shift+A`). You should see:
- The response from the model in Zed
- A trace in the Candela dashboard at `http://localhost:8181`

---

## 💻 OpenCode Integration

[OpenCode](https://opencode.ai/) is an open-source terminal AI coding agent. It connects directly
to `localhost` — no tunnel needed.

### Prerequisites

1. **Candela running locally**: `nix develop -c go run ./cmd/candela-server`
2. **OpenCode installed**: `npm install -g opencode-ai` (or use `npx -y opencode-ai`)
3. **GCP ADC** (for Anthropic/Claude): `candela auth login` (or `gcloud auth application-default login`)

### Step 1: Create `opencode.json`

Create `opencode.json` in your project root (not `.opencode.json`):

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "candela-anthropic": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Claude via Candela (Vertex AI)",
      "options": {
        "baseURL": "http://localhost:8181/proxy/anthropic/v1"
      },
      "models": {
        "claude-sonnet-4-20250514": {
          "name": "Claude Sonnet 4"
        },
        "claude-opus-4-20250514": {
          "name": "Claude Opus 4"
        }
      }
    },
    "candela-gemini": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Gemini via Candela",
      "options": {
        "baseURL": "http://localhost:8181/proxy/gemini-oai/v1"
      },
      "models": {
        "gemini-2.5-pro": {
          "name": "Gemini 2.5 Pro"
        },
        "gemini-2.5-flash": {
          "name": "Gemini 2.5 Flash"
        }
      }
    },
    "candela-openai": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "OpenAI via Candela",
      "options": {
        "baseURL": "http://localhost:8181/proxy/openai/v1"
      },
      "models": {
        "gpt-4o": {
          "name": "GPT-4o"
        },
        "o3-mini": {
          "name": "o3-mini"
        }
      }
    }
  }
}
```

### Step 2: Register credentials via `/connect`

Launch OpenCode and register each provider:

```bash
npx -y opencode-ai
```

Inside the TUI:

1. Type `/connect`
2. Scroll to **"Other"** and select it
3. Enter provider ID: `candela-anthropic`
4. Enter API key: `candela` (placeholder — Candela injects ADC for Vertex AI)

Repeat for other providers if needed:
- Provider ID: `candela-gemini`, API key: your Gemini API key
- Provider ID: `candela-openai`, API key: your OpenAI `sk-...` key

### Step 3: Select a model

Type `/models` in the TUI and select a model under **"Claude via Candela (Vertex AI)"**,
**"Gemini via Candela"**, or **"OpenAI via Candela"**.

### Verify

Send a message in the OpenCode TUI. You should see:
- The response from the model in OpenCode
- A trace in the Candela dashboard at `http://localhost:8181`

### Anthropic Prerequisites

1. Run `candela auth login` (or `gcloud auth application-default login`)
2. Set `vertex_ai.project_id` in `config.yaml` to your GCP project
3. Enable the Vertex AI API and request Claude model access in Model Garden

### Troubleshooting

#### OpenCode Hangs, Shows Stale Models, or Behaves Unexpectedly

If OpenCode hangs, shows stale models, or behaves unexpectedly after config changes, delete the OpenCode database:

```bash
rm -rf ~/.local/share/opencode/opencode.db*
```

Then restart OpenCode. This clears cached state (model lists, provider connections, etc.) and forces a fresh sync.

#### Model Not Found Errors

Ensure the model IDs in your `opencode.json` match what the provider expects. Model versions get retired (e.g. `codestral-2501` → `codestral-2`). Check the Candela server logs for the exact model ID being sent.

#### `no pricing configured for model X`

The model needs a pricing entry in Candela. Contact your admin or add it to the cost calculator.

#### Connection Refused on `localhost:8181`

Make sure the Candela server is running (`candela server` or the Cloud Run instance).

---

## 💎 Gemini CLI Integration

[Gemini CLI](https://geminicli.com/) is Google's official terminal AI coding assistant. It supports custom API
endpoints via environment variables — route all traffic through Candela with two exports.

### Prerequisites

1. **Candela running locally**: `nix develop -c go run ./cmd/candela-server`
2. **Gemini CLI installed**: `npm install -g @google/gemini-cli` (or see [geminicli.com](https://geminicli.com/docs/get-started/installation))
3. **Gemini API key**: Required for `GEMINI_API_KEY`

### Setup

Set two environment variables in your shell profile (`~/.zshrc`, `~/.bashrc`, etc.):

```bash
# Route all Gemini CLI API traffic through Candela
export GOOGLE_GEMINI_BASE_URL="http://localhost:8181/proxy/google"

# Your Gemini API key (forwarded by Candela to upstream)
export GEMINI_API_KEY="your-gemini-api-key"
```

That's it. Launch `gemini` as usual — every request is now proxied through Candela.

> **💡 Why does this work?** Gemini CLI uses `GOOGLE_GEMINI_BASE_URL` to override the default
> `https://generativelanguage.googleapis.com` endpoint. Candela's `/proxy/google/` route speaks
> the **native Gemini API format** — no translation needed. The CLI allows plain `http://` for
> `localhost` / `127.0.0.1` / `[::1]`, so no TLS is required for local proxying.

### Optional: Export Gemini CLI Telemetry to Candela

Gemini CLI has built-in OTLP telemetry support. You can point it at Candela's OTel Collector to
get **client-side spans** (tool use, session duration) alongside **proxy spans** (tokens, cost, TTFB):

```bash
# Enable Gemini CLI's native telemetry export
export GEMINI_TELEMETRY_ENABLED=true
export GEMINI_TELEMETRY_TARGET=local
export GEMINI_TELEMETRY_USE_COLLECTOR=true
export GEMINI_TELEMETRY_OTLP_ENDPOINT="http://localhost:4318"
export GEMINI_TELEMETRY_OTLP_PROTOCOL=http
```

This gives you end-to-end visibility: client-side session spans correlated with server-side
LLM proxy spans in a single trace tree.

### Verify

1. Run `gemini` in any project directory
2. Send a prompt — you should see the response in your terminal
3. Check the Candela dashboard at `http://localhost:8181` for a new trace

### Using with Anthropic (Claude via Vertex AI)

Gemini CLI natively speaks the Gemini API. To use **Claude** through Gemini CLI, you would need a
separate tool (see [OpenCode Integration](#-opencode-integration) or [Zed Integration](#️-zed-integration))
since Gemini CLI does not support OpenAI-compatible endpoints.

---

## 🤖 Google ADK Integration

Route [ADK](https://adk.dev/) agent LLM calls through Candela with one line:

```python
from google.adk.agents import Agent
from google.adk.models import Gemini

agent = Agent(
    model=Gemini(
        model="gemini-2.0-flash",
        base_url="http://localhost:8080/proxy/google",  # → candela-sidecar
    ),
    name="my_agent",
    instruction="You are a helpful assistant.",
)
```

For full observability with unified OTel traces (agent DAG + proxy spans in one trace tree), see the complete [ADK Integration Guide](adk-integration.md).

---

## 🚫 Model Allowlist / Policy Gate

Candela supports a model allowlist that restricts which models users can access through the proxy. When configured, requests to unlisted models receive a **403 Forbidden** response with an audit log entry.

### Configuration

Add a `policy.allowed_models` section under `proxy:` in `config.yaml`:

```yaml
proxy:
  policy:
    allowed_models:
      - provider: openai
        models: ["gpt-4o", "gpt-4o-mini"]
      - provider: anthropic
        models: ["claude-sonnet-4-*"]    # glob patterns supported
      - provider: gemini-oai
        models: ["gemini-2.5-flash-*", "gemini-2.5-pro-*"]
```

### Behavior

- **Glob patterns**: Use `*` wildcards to match model families (e.g., `claude-sonnet-4-*` matches all dated variants)
- **Omit to allow all**: If `policy.allowed_models` is omitted or empty, all models are allowed (backward compatible)
- **403 response**: Blocked requests return `403 Forbidden` with a JSON error body:
  ```json
  {"error": {"message": "model not allowed by policy", "type": "forbidden", "code": 403}}
  ```
- **Audit trail**: Every blocked request is logged with the user ID, requested model, and provider for security auditing

---

## 🏷️ Access Tag Gating (Per-User, Per-Model)

While `policy.allowed_models` is a **config-level allowlist** that applies uniformly to all users (all-or-nothing), **access tag gating** provides **per-user, per-model** granular control.

| Mechanism | Scope | Granularity | Configuration |
|-----------|-------|-------------|---------------|
| `policy.allowed_models` | Global (all users) | Per-provider model list | `config.yaml` |
| `access_tags` / `required_access` | Per-user, per-model | Tag-based intersection | User record + Model catalog |
| `allowed_tenants` | Per-tenant, per-model | Tenant membership | Model catalog |

### How They Interact

Both gates are evaluated **independently** and both must pass:

1. **`allowed_models`** — Is this model allowed at the config level? (If omitted, all models pass.)
2. **Access tag gate** — Does this user have the required tags for this model? (If `required_access` is empty, all users pass.)
3. **Tenant gate** — Does this user's tenant match `allowed_tenants`? (If empty, all tenants pass.)

A request is blocked if **any** gate denies it.

### Example

```yaml
# config.yaml — global allowlist (all users)
proxy:
  policy:
    allowed_models:
      - provider: anthropic
        models: ["claude-sonnet-4-*", "claude-opus-4-*"]
```

```
# Model catalog — per-model gate
claude-opus-4-20250514:
  required_access: ["opus"]        # only users with "opus" tag
  allowed_tenants: ["acme-corp"]   # only acme-corp tenant
```

For full details on tag semantics, admin bypass, and SA behavior, see [Access Tag Gating in security.md](security.md#access-tag-gating).

---

## 🛠️ Advanced Proxy Config

Configuration is done via `config.yaml`:

```yaml
proxy:
  enabled: true
  project_id: "my-gcp-project"

  # Vertex AI (required for Anthropic)
  vertex_ai:
    project_id: "my-gcp-project"
    region: "us-central1"
    caching_mode: "auto"  # off | auto | system-only

  # Selective provider activation — only listed providers are registered.
  # If omitted or empty, all providers are enabled.
  # Valid values: openai, google, anthropic, anthropic-vertex, anthropic-direct, anthropic-bedrock, gemini-oai, gemini-vertex
  providers:
    - openai
    - google
    - anthropic
    - anthropic-vertex
    - anthropic-direct
    # - anthropic-bedrock  # Uncomment to enable AWS Bedrock
    - gemini-oai
    - gemini-vertex

  # Observability Span Content Sanitization (#590)
  # Max characters stored for prompt, completion, and reasoning content in spans.
  # Also automatically scrubs API keys, PEM private keys, SSNs, and emails.
  # Default: 1000 characters. Set to -1 for unlimited length (scrubbing still applies).
  max_content_len: 1000

  # Max incoming request body size in bytes (default: 33554432 / 32 MiB)
  max_request_body_bytes: 33554432

  # Optional extra headers forwarded upstream (e.g. Antigravity customHeaders).
  # Security-sensitive headers (Authorization, Cookie, Host, X-Api-Key,
  # X-Goog-Api-Key, Traceparent, X-Candela-*, X-Goog-IAP-*) are blocked.
  passthrough_headers:
    - X-Corporate-BU
```

---

## 🗃️ Anthropic Prompt Caching

Anthropic's [prompt caching](https://docs.anthropic.com/en/docs/build-with-claude/prompt-caching)
reduces costs up to **90%** and latency up to **85%** for multi-turn conversations by caching
the system prompt and conversation prefix on Anthropic's servers.

Candela automatically injects `cache_control` breakpoints into translated Anthropic requests.
This is controlled by the **caching mode**.

### Caching Modes

| Mode | System Prompt | Last User Message | Best For |
|------|:---:|:---:|---|
| `auto` (default) | ✅ cached | ✅ cached | Most use cases — maximum cost savings |
| `system-only` | ✅ cached | ❌ not cached | Frequently changing conversation history |
| `off` | ❌ no caching | ❌ no caching | Debugging, or when you manage caching yourself |

### Configuration

#### Via `config.yaml` (sidecar)

```yaml
vertex_ai:
  project: "my-project"
  region: "us-central1"
  caching_mode: "auto"  # off | auto | system-only
  cache_ttl: 5m         # Cache entry lifetime: 5m (default, 1.25x write cost) or 1h (2x write cost, ideal for coding sessions)
```

#### Via `config.yaml` (Cloud Run server)

```yaml
proxy:
  vertex_ai:
    project_id: "my-project"
    region: "us-central1"
    caching_mode: "auto"  # off | auto | system-only
    cache_ttl: 5m         # Cache entry lifetime: 5m (default, 1.25x write cost) or 1h (2x write cost, ideal for coding sessions)
```

### Runtime Toggling (No Restart Required)

The caching mode can be changed at runtime via the sidecar's management API:

```bash
# Check current mode
curl http://localhost:8080/_local/api/config

# Switch to system-only
curl -X POST http://localhost:8080/_local/api/config/caching \
  -H "Content-Type: application/json" \
  -d '{"anthropic": "system-only"}'

# Disable caching
curl -X POST http://localhost:8080/_local/api/config/caching \
  -H "Content-Type: application/json" \
  -d '{"anthropic": "off"}'
```

The Candela Desktop app also provides a segmented control in **Settings → Performance**
to toggle between modes with immediate effect.

### Per-Request Override via Header

Clients can override the server's default caching mode on individual requests
using the `X-Candela-Caching` header:

```bash
# Force caching off for this one request
curl http://localhost:8080/proxy/anthropic/v1/chat/completions \
  -H "X-Candela-Caching: off" \
  -H "Content-Type: application/json" \
  -d '{"model": "claude-sonnet-4-20250514", "messages": [...]}'
```

Valid header values: `off`, `auto`, `system-only`.

The header is stripped before forwarding to the upstream provider and does not
persist — the server's configured default is restored after each request.

> **💡 Team Mode**: In team deployments (Desktop → Cloud Run → Vertex AI), the
> `X-Candela-Caching` header lets each developer control their own caching
> strategy without affecting the server's default for other users.

### How It Works

When caching is enabled, Candela injects `cache_control: {"type": "ephemeral"}`
breakpoints into the translated Anthropic request:

1. **System prompt breakpoint** — caches the system instructions (both `auto` and `system-only`)
2. **Last user message breakpoint** — caches the conversation prefix (`auto` only)

This follows [Anthropic's recommended two-breakpoint pattern](https://docs.anthropic.com/en/docs/build-with-claude/prompt-caching#cache-limitations)
for maximum cache reuse across turns.

### Backward Compatibility

- `caching_mode: "auto"` is the default (caching ON) — no config change needed
- The old `disable_prompt_caching: true` is equivalent to `caching_mode: "off"`
- Boolean values (`true`/`false`) are accepted: `true` → `auto`, `false` → `off`

---

## 🚀 Google Antigravity (Enterprise Gateway)

Candela supports [Google Antigravity Enterprise Gateway](https://docs.cloud.google.com/gemini/enterprise/docs/ai-developer-tools/deploy-enterprise-gateway) in two modes while preserving per-developer budgets, IAP identity, and span attribution:

### Wire Protocols (`genai` vs `openai`)
- **`genai` (default, Gemini-only + ACP)**: `http://127.0.0.1:8181/proxy/gemini-vertex` (`wireProtocol: "genai"`). Works across all Antigravity surfaces — the Antigravity desktop app, `agy` CLI, VS Code, JetBrains, and Zed (ACP requires `genai`).
- **`openai` (multi-provider)**: `http://127.0.0.1:8181` (`wireProtocol: "openai"`). Routes through Candela's unified `/v1/chat/completions` router so `agy` CLI, Antigravity App, and VS Code can use **Claude (Opus/Sonnet/Haiku), Gemini, DeepSeek, Qwen, GLM, Mistral, and xAI Grok** in the same session. *(JetBrains/Zed ACP does not support `openai`.)*
- **Provider registration**: If `proxy.providers` is explicitly configured on `candela-server`, include `gemini-vertex` for `genai` mode.
- **Built-in support (`gemini-vertex` / `google`)**:
  - Action-aware Vertex AI path rewriting across `v1beta` and `v1beta1` (`:streamGenerateContent`, `:generateContent`, `:countTokens`).
  - Preserves `?alt=sse` while stripping placeholder `?key=` query parameters on managed-auth routes.
  - Extracts token usage, cached token counts (`cachedContentTokenCount`), model versions, and `thought_signature` values from Google SSE streams (`data: {...}` and `data:{...}`).
  - Returns local `200 OK ({})` for Antigravity telemetry endpoints (`/v1beta:*`, `/v1beta1:*`, and root `/v1beta:recordMetrics` / `/v1beta1:recordMetrics`).
  - Allows up to `60m` for streaming requests (`5m` for non-streaming) and forwards `User-Agent`, `X-Goog-Api-Client`, and `X-Cost-Center`.
  - If hosting `candela-server` on Cloud Run, set service request `timeout = "3600s"` (Serverless NEG GLB backends defer to Cloud Run's timeout).

### Prerequisites (Team Mode)

Both modes require `candela` running in **team mode** (`remote`, `audience`, and `iap_service_account` configured in `~/.config/candela/config.yaml`, or pointing directly at a `candela-server` instance configured with Vertex AI):

```bash
candela auth login --provider gcp
candela start
```

> **Note:** Both the `agy` CLI quickstart and managed `admin_settings.json` setup below require this local proxy (in team mode) to be running first.

### Quickstart (`agy` CLI)

```bash
# Gemini-only (genai, default):
eval "$(candela antigravity env)"

# Multi-provider (Claude, Gemini, DeepSeek, Qwen, GLM, Mistral, Grok):
eval "$(candela antigravity env --protocol openai)"

agy --print-timeout=60s -p="Reply with the exact word: PONG"
```

`candela antigravity env` reads your configured `port` from `~/.config/candela/config.yaml` (default `8181`), discovers available models from `/v1/models` (or falls back to defaults), and prints `AGY_LLM_GATEWAY_URL`, `AGY_LLM_GATEWAY_API_KEY`, `AGY_LLM_GATEWAY_WIRE_PROTOCOL`, `AGY_LLM_GATEWAY_MODELS`, and `AGY_LLM_GATEWAY_TIER_{PRO,FLASH,FLASH_LITE}`. Setting `AGY_LLM_GATEWAY_MODELS` ensures Gemini 4 (and non-Gemini models in `openai` mode) appear in `agy models` instead of only the 3 legacy Gemini 3.x preview defaults.

Use `--fish` for Fish shell (`candela antigravity env --fish | source`), `--models <csv>` to pin an explicit list, or `--no-models` to omit model/tier exports.

### Managed Config (`admin_settings.json`)

For the Antigravity desktop app and IDE extensions (including JetBrains and Zed ACP), run:

```bash
candela antigravity setup
# Or for multi-provider desktop app / VS Code:
candela antigravity setup --protocol openai --models "gemini-4-neon,claude-opus-5.5,claude-sonnet-5.5"
```

This creates or updates `admin_settings.json` (preserving existing `models` unless `--models` is passed, and preserving `customHeaders`) at `/Library/Application Support/Antigravity/admin_settings.json` (macOS), `/etc/antigravity/admin_settings.json` (Linux), or `%ProgramData%\Antigravity\admin_settings.json` (Windows), or prints the `sudo` command if elevated permissions are required:

```json
{
  "gateway": {
    "enabled": true,
    "url": "http://127.0.0.1:8181/proxy/gemini-vertex",
    "apiKey": "candela-local",
    "wireProtocol": "genai"
  }
}
```

### Routing Behavior, Orchestrator Mode & Verification

- **Without env vars or `admin_settings.json`:** Antigravity falls back to Google's standard backend directly (bypassing Candela, with no spans or cost attribution).
- **Shell exports vs. IDE:** `AGY_LLM_GATEWAY_*` in shell profiles only covers the `agy` CLI; the Antigravity desktop app and IDE integrations require `admin_settings.json`.
- **Orchestrator mode limitation:** Antigravity's built-in **Orchestrator** model (`gemini-pro-orchestrator`) is not currently exposed by Antigravity in Enterprise Gateway mode under either wire protocol. For multi-step workflows through Candela, select a single reasoning model (e.g. `gemini-4-neon` or `claude-opus-5.5`), use `/plan`, and rely on subagents mapped via `AGY_LLM_GATEWAY_TIER_PRO`, `AGY_LLM_GATEWAY_TIER_FLASH`, and `AGY_LLM_GATEWAY_TIER_FLASH_LITE`.
- **Fail-closed when configured:** Once `AGY_LLM_GATEWAY_*` or `admin_settings.json` is configured, requests fail closed (`connection refused`) if `candela` is stopped rather than silently bypassing the proxy.
- **Check configuration & route:** Run `candela antigravity status` (or `candela doctor`) to detect port mismatches, missing team mode, or stopped-proxy fail-closed states, and `candela antigravity verify` (or `candela antigravity verify --protocol openai`) to probe the configured route.
- **Verify traces:** Confirm calls appear in Candela's trace UI (`_local/` or your remote UI) with `provider = gemini-vertex` (or the routed provider name in `openai` mode).

---

## 📡 What is Captured?

For every request, Candela creates a **span** containing:
- **Attributes**: `llm.model`, `llm.provider`, `llm.usage.total_tokens`, `candela.cost_usd`.
- **Events**: The full `request.body` and `response.body`.
- **Status**: Error rates and latency metrics.

### SSE Streaming
If your request specifies `stream: true`, Candela will:
1. Proxy the streaming response to your client immediately (minimal latency impact).
2. Buffer the chunks in memory.
3. Once the stream ends, it parses the buffered chunks to extract final token usage and completion content.
4. Asynchronously saves the trace to the backend.

### Format Translation (Anthropic)
For translated providers, Candela:
1. Translates the OpenAI-format request to Anthropic Messages format.
2. Rewrites the URL path for Vertex AI's project-scoped endpoint.
3. Injects ADC credentials automatically.
4. Translates the Anthropic response back to OpenAI format before returning to the client.
5. Observability spans capture the **raw upstream** data for accurate token counting.

---

## 🔐 Security & Auth

- **OpenAI / Gemini**: The proxy **forwards** your existing `Authorization` header to the upstream provider. It does not store keys.
- **Anthropic (Vertex AI)**: The proxy **injects** a GCP access token from Application Default Credentials. The token auto-refreshes — no manual token management needed.
- For Anthropic, ensure your local environment has `GOOGLE_APPLICATION_CREDENTIALS` or you are authenticated via `candela auth login` (or `gcloud auth application-default login`).
