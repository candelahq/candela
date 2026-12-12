// Package proxy implements an LLM API proxy that captures requests/responses
// and creates observability spans. Supports OpenAI, Google Gemini, and Anthropic (via Vertex AI).
//
// Usage:
//
//	client = OpenAI(base_url="http://localhost:8080/proxy/openai/v1")
//	client = anthropic.Anthropic(base_url="http://localhost:8080/proxy/anthropic")
//
// The proxy forwards requests transparently, captures the full exchange,
// extracts token usage, calculates cost, and stores as a trace.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/candelahq/candela/pkg/attribution"
	"github.com/candelahq/candela/pkg/auth"
	"github.com/candelahq/candela/pkg/billing"
	"github.com/candelahq/candela/pkg/catalog"
	"github.com/candelahq/candela/pkg/cloudauth"
	"github.com/candelahq/candela/pkg/costcalc"
	"github.com/candelahq/candela/pkg/notify"
	candelaotel "github.com/candelahq/candela/pkg/otel"
	"github.com/candelahq/candela/pkg/proxy/spendoutbox"
	"github.com/candelahq/candela/pkg/storage"
)

// SpanSubmitter is the interface for submitting spans to the processing pipeline.
type SpanSubmitter interface {
	SubmitBatch(spans []storage.Span)
}

// FormatTranslator handles request/response format translation between the client
// format (e.g. OpenAI Chat Completions) and the upstream provider format.
// A nil FormatTranslator means transparent passthrough.
type FormatTranslator interface {
	// TranslateRequest converts the client request body to the upstream format.
	// Returns the translated body, extracted model name, and any error.
	TranslateRequest(body []byte) (translated []byte, model string, err error)

	// TranslateResponse converts the upstream response body to the client format.
	TranslateResponse(body []byte, model string) ([]byte, error)

	// TranslateStreamChunk converts upstream SSE bytes to client format.
	// state persists across calls for a single stream: it keeps a consistent
	// chunk ID, the usage seen so far, and any incomplete trailing line.
	// On the first call it should point to a zero StreamState.
	TranslateStreamChunk(chunk []byte, model string, state *StreamState) ([]byte, error)
}

// PathRewriter rewrites the upstream URL path for provider-specific routing
// (e.g. Vertex AI's project-scoped model endpoints). A nil PathRewriter
// means the path from the client request is forwarded as-is.
type PathRewriter interface {
	// RewritePath returns the upstream URL path for the given model.
	// streaming indicates whether this is a streaming request.
	RewritePath(model string, streaming bool) string
}

// ActionPathRewriter is an optional extension of PathRewriter for providers
// whose upstream URL path depends on the incoming path (e.g. preserving
// API version v1beta1 or non-generative actions like :countTokens).
type ActionPathRewriter interface {
	RewritePathForRequest(origPath, model string, streaming bool) string
}

// DefaultVertexAnthropicVersion is the API version required by Vertex AI rawPredict
// for Anthropic models. Override via Provider.AnthropicVersion if Vertex AI
// introduces a newer version.
const DefaultVertexAnthropicVersion = "vertex-2023-10-16"

// maxStreamDuration is the maximum duration for a streaming upstream request,
// even when using a detached context (context.WithoutCancel). This prevents
// unbounded goroutine/connection leaks if upstream goes silent.
const maxStreamDuration = 60 * time.Minute

// maxNonStreamDuration is the maximum duration for a non-streaming upstream
// request, preserving the previous 5-minute ceiling so an upstream that stalls
// after sending headers cannot hold connections or budget reservations for an hour.
const maxNonStreamDuration = 5 * time.Minute

// DefaultMaxRequestBodyBytes is the default maximum request body size accepted
// by the proxy (32 MiB — aligns with Cloud Run's HTTP/1.1 request size limit).
const DefaultMaxRequestBodyBytes int64 = 32 << 20

func upstreamRequestTimeout(isStreaming bool) time.Duration {
	if isStreaming {
		return maxStreamDuration
	}
	return maxNonStreamDuration
}

// Provider defines an LLM API provider configuration.
type Provider struct {
	Name        string `yaml:"name"`     // "openai", "google", "anthropic", "gemini-oai", "anthropic-bedrock"
	UpstreamURL string `yaml:"upstream"` // e.g. "https://api.openai.com"

	// Host is the upstream hostname for SNI matching in transparent proxy mode.
	// If empty, derived automatically from UpstreamURL.
	Host string `yaml:"host,omitempty"`

	// HostPattern is a wildcard pattern for SNI matching (e.g. "*.aiplatform.googleapis.com").
	// When set, takes precedence over Host for wildcard matching.
	HostPattern string `yaml:"host_pattern,omitempty"`

	// Intercept controls whether the transparent proxy listener intercepts connections
	// to this provider's host. Providers sharing a host with another (already intercepted)
	// provider should set this to false to avoid duplicate entries.
	// Default: true (nil pointer = true).
	Intercept *bool `yaml:"intercept,omitempty"`

	// FormatTranslator handles format translation (nil = transparent passthrough).
	FormatTranslator FormatTranslator `yaml:"-"`

	// PathRewriter rewrites upstream URL paths (nil = forward client path).
	PathRewriter PathRewriter `yaml:"-"`

	// TokenSource provides auto-refreshing auth tokens (e.g. GCP ADC). Nil = forward client auth.
	TokenSource oauth2.TokenSource `yaml:"-"`

	// RequestSigner signs outbound requests for providers that use request-level
	// signing rather than Bearer tokens (e.g., AWS SigV4 for Bedrock).
	// When set, takes precedence over TokenSource for auth injection.
	RequestSigner cloudauth.RequestSigner `yaml:"-"`

	// AnthropicVersion overrides the anthropic_version injected into Vertex AI
	// rawPredict bodies. Empty = DefaultVertexAnthropicVersion.
	AnthropicVersion string `yaml:"-"`

	// APIKey is a static API key for authenticating with the upstream provider.
	// Used by custom providers configured via YAML (populated from AuthEnvVar).
	// When set, injected as "Authorization: Bearer <key>" unless AuthHeader
	// is specified, in which case it is injected as "<AuthHeader>: <key>".
	APIKey string `yaml:"-"`

	// AuthHeader overrides the header name used to send APIKey.
	// If empty, defaults to "Authorization" with "Bearer " prefix.
	// Examples: "x-api-key", "X-Auth-Token".
	AuthHeader string `yaml:"-"`
}

// EffectiveHost returns the hostname used for SNI matching.
// Returns Host if explicitly set, otherwise parses hostname from UpstreamURL.
func (p Provider) EffectiveHost() string {
	if p.Host != "" {
		return p.Host
	}
	u, err := url.Parse(p.UpstreamURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// ShouldIntercept returns whether the transparent proxy should intercept
// connections to this provider's host. Defaults to true if Intercept is nil.
func (p Provider) ShouldIntercept() bool {
	if p.Intercept != nil {
		return *p.Intercept
	}
	return true
}

// SNIMap maps TLS SNI hostnames to their corresponding provider names.
// Used by the transparent proxy listener to route intercepted connections.
type SNIMap struct {
	// exact maps exact hostnames (e.g. "api.openai.com") → provider name.
	exact map[string]string
	// wildcards maps wildcard suffixes (e.g. ".aiplatform.googleapis.com" or
	// "-aiplatform.googleapis.com") → provider name.
	// Stored as the literal suffix after the "*" character.
	wildcards map[string]string
}

// BuildSNIMap creates an SNI hostname→provider lookup from a list of providers.
// Only providers where ShouldIntercept() returns true are included.
// Duplicate hostnames are deduplicated (first provider wins).
func BuildSNIMap(providers []Provider) *SNIMap {
	m := &SNIMap{
		exact:     make(map[string]string),
		wildcards: make(map[string]string),
	}
	for _, p := range providers {
		if !p.ShouldIntercept() {
			continue
		}
		// Register wildcard pattern if present.
		if p.HostPattern != "" {
			// Store the suffix after "*" (e.g. "*.foo.com" → ".foo.com",
			// "*-foo.com" → "-foo.com").
			suffix := strings.TrimPrefix(p.HostPattern, "*")
			if _, exists := m.wildcards[suffix]; !exists {
				m.wildcards[suffix] = p.Name
			}
			continue
		}
		// Register exact hostname.
		host := p.EffectiveHost()
		if host == "" {
			continue
		}
		if _, exists := m.exact[host]; !exists {
			m.exact[host] = p.Name
		}
	}
	return m
}

// Lookup returns the provider name for the given SNI hostname.
// Checks exact matches first, then wildcard suffix matches.
// Returns the provider name and true if found, empty string and false otherwise.
func (m *SNIMap) Lookup(hostname string) (provider string, ok bool) {
	if m == nil {
		return "", false
	}
	// Exact match.
	if name, found := m.exact[hostname]; found {
		return name, true
	}
	// Wildcard suffix match: e.g. "us-central1-aiplatform.googleapis.com"
	// matches "*-aiplatform.googleapis.com" (suffix "-aiplatform.googleapis.com").
	// Also supports subdomain wildcards: "sub.example.com" matches
	// "*.example.com" (suffix ".example.com").
	for suffix, name := range m.wildcards {
		if len(hostname) > len(suffix) &&
			hostname[len(hostname)-len(suffix):] == suffix {
			return name, true
		}
	}
	return "", false
}

// Hosts returns all unique hostnames and patterns registered in the map.
// Useful for generating enforcement resources (FQDNNetworkPolicy, Tetragon).
func (m *SNIMap) Hosts() []string {
	if m == nil {
		return nil
	}
	hosts := make([]string, 0, len(m.exact)+len(m.wildcards))
	for h := range m.exact {
		hosts = append(hosts, h)
	}
	for suffix := range m.wildcards {
		hosts = append(hosts, "*"+suffix)
	}
	return hosts
}

// Proxy handles LLM API proxying with observability.
type Proxy struct {
	providers map[string]Provider
	submitter SpanSubmitter
	calc      *costcalc.Calculator
	client    *http.Client
	projectID string
	breakers  map[string]*CircuitBreaker
	spanSem   chan struct{} // bounds concurrent async span-creation goroutines
	asyncSem  chan struct{} // bounds best-effort async goroutines (touch-active, budget notify)

	// Retry/fallback support.
	retryConfig      RetryConfig
	fallbackResolver *FallbackResolver

	// Optional dependencies for team-mode features.
	// Protected by setupMu for safe concurrent writes during startup (#650).
	// Reads are safe without RLock because setters are called before
	// ListenAndServe — the HTTP server's Start acts as a happens-before barrier.
	setupMu  sync.RWMutex
	users    storage.UserStore         // Budget deduction (nil = no budget tracking)
	budgetCk *notify.BudgetChecker     // Budget threshold notifications (nil = no alerts)
	catalog  catalog.ModelCatalogStore // Access gate lookups (nil = gates skipped)

	compatModels     []CompatModel // configured models for per-provider /models responses
	modelListJSON    atomic.Value  // cached []byte JSON response for /v1/models
	modelProviderMap atomic.Value  // cached map[string]string (model→provider) for O(1) lookups
	modelAliasMap    atomic.Value  // cached map[string]string (alias→canonical model ID)
	compatMu         sync.RWMutex  // guards compatModels reads during refresh

	// CRIT-3: Durable outbox for failed DeductSpend calls.
	spendOutbox storage.SpendOutbox

	// #277/#278: Per-request cost cap and per-model daily spend limits.
	config       Config        // retained for limit config access
	spendTracker *SpendTracker // per-user per-model daily spend tracker (nil if no limits)

	// #721: Per-user model limit cache — merges Firestore limits with YAML
	// defaults. Nil in solo mode (no UserStore). 60s TTL, fail-open.
	modelLimits *modelLimitCache

	// #207: Model allowlist policy gate.
	policy *ModelPolicy

	// HIGH-2: Service account spend tracking (micro-USD for precision).
	saSpendMicroUSD atomic.Int64

	// Per-service-account in-process rate limiter.
	saRL *saRateLimiter

	// #608: Default daily budget for SAs without an explicit budget.
	// When > 0, SAs hitting ReasonNoBudget are auto-provisioned with this limit.
	saDefaultBudgetUSD float64
	saProvisionFlight  singleflight.Group // coalesces concurrent first-request provisions
	saProvisioned      sync.Map           // tracks which SA IDs have been successfully provisioned

	// TOCTOU mitigation: tracks in-flight spend between CheckBudget and
	// DeductSpend. Without this, concurrent requests all pass CheckBudget
	// because none have been recorded in Firestore yet.
	pendingSpend *pendingSpendTracker

	// Task-level TOCTOU mitigation: tracks in-flight spend per jobID
	// between CheckTaskBudget and DeductTaskSpend. Prevents concurrent
	// subagents in the same task from blowing through the task budget.
	taskPendingSpend *pendingSpendTracker

	// HIGH-5: Spans dropped at proxy semaphore (circuit breaker full).
	droppedSpans atomic.Int64

	// #333: Best-effort async ops dropped when asyncSem is full.
	droppedAsync atomic.Int64

	// Gemini thought_signature cache for gemini-oai thinking+tools
	thoughtSigs *ThoughtSignatureStore

	// #590: Max span content length in characters (0 = unlimited when IncludeContent is true).
	maxContentLen  int
	includeContent bool

	// StrictSABudget returns 503 instead of failing open when SA budget auto-provision fails.
	strictSABudget bool

	// OTel metrics instruments (optional).
	metrics *candelaotel.ProxyMetrics

	// Maximum incoming request body size in bytes (default: DefaultMaxRequestBodyBytes).
	maxRequestBodyBytes int64

	// SA-gated Flex PayGo routing policy for Vertex AI Gemini providers.
	flexPayGoAllowlist   *auth.ServiceAccountAllowlist
	flexPayGoAllowGlobal bool

	// Additional canonicalized request headers forwarded upstream.
	passthroughHeaders []string
}

const (
	flexPayGoRequestTypeHeader       = "X-Vertex-AI-LLM-Request-Type"
	flexPayGoSharedRequestTypeHeader = "X-Vertex-AI-LLM-Shared-Request-Type"
	flexPayGoSharedValue             = "shared"
	flexPayGoFlexValue               = "flex"
)

// Option configures optional policies on a Proxy instance.
type Option func(*Proxy)

// WithFlexPayGoPolicy restricts Vertex AI Flex PayGo header forwarding and
// optional per-request global endpoint routing to service accounts on allowlist.
func WithFlexPayGoPolicy(allowlist *auth.ServiceAccountAllowlist, allowGlobal bool) Option {
	return func(p *Proxy) {
		p.flexPayGoAllowlist = allowlist
		p.flexPayGoAllowGlobal = allowGlobal
	}
}

// Config holds proxy configuration.
type Config struct {
	Providers      []Provider                `yaml:"providers"`
	ProjectID      string                    `yaml:"project_id"`
	MaxRequestCost float64                   `yaml:"max_request_cost_usd"` // Per-request cost cap (0 = disabled)
	DailyLimits    []SpendLimitConfig        `yaml:"daily_limits"`         // Per-model daily spend limits
	Policy         *PolicyConfig             `yaml:"policy"`               // Model allowlist policy (nil = all allowed)
	Catalog        catalog.ModelCatalogStore `yaml:"-"`                    // Injected; used for access gate lookups

	// Retry/fallback configuration for upstream requests.
	Retry    RetryConfig    `yaml:"retry"`
	Fallback FallbackConfig `yaml:"fallback"`

	// HTTP transport tuning for upstream LLM provider connections.
	MaxIdleConns        int `yaml:"max_idle_conns"`          // default: 200
	MaxIdleConnsPerHost int `yaml:"max_idle_conns_per_host"` // default: 50
	MaxConnsPerHost     int `yaml:"max_conns_per_host"`      // default: 100

	// IncludeContent enables capturing prompt, completion, and reasoning content on spans.
	// Default: false (Zero-PHI).
	IncludeContent bool `yaml:"include_content"`

	// #590: Max span content length in characters when IncludeContent is true (default: 1000, -1 = unlimited).
	MaxContentLen int `yaml:"max_content_len"`

	// StrictSABudget fails closed with 503 if service-account budget auto-provisioning fails.
	StrictSABudget bool `yaml:"strict_sa_budget"`

	// Metrics holds optional OTel metric instruments for the proxy.
	Metrics *candelaotel.ProxyMetrics `yaml:"-"`

	// MaxRequestBodyBytes caps incoming request body size (default: DefaultMaxRequestBodyBytes / 32 MiB).
	MaxRequestBodyBytes int64 `yaml:"max_request_body_bytes"`

	// PassthroughHeaders lists additional HTTP header names to forward upstream
	// (e.g. X-Corporate-BU). Security-sensitive and hop-by-hop headers are blocked.
	PassthroughHeaders []string `yaml:"passthrough_headers"`
}

// DefaultProviders returns the standard LLM provider configurations.
// Anthropic uses Vertex AI endpoint — set VERTEX_REGION and GCP_PROJECT env vars.
func DefaultProviders() []Provider {
	return []Provider{
		{Name: "openai", UpstreamURL: "https://api.openai.com"},
		{Name: "google", UpstreamURL: "https://generativelanguage.googleapis.com"},
		// Gemini via OpenAI-compatible API. Use this with Cursor and other OpenAI-compat clients.
		{Name: "gemini-oai", UpstreamURL: "https://generativelanguage.googleapis.com/v1beta/openai"},
		// Gemini via Vertex AI native endpoint. No format translation — client speaks
		// native Gemini API (generateContent/streamGenerateContent). Supports thought_signature
		// passthrough for Gemini 3.x thinking models. Candela handles GCP auth (ADC).
		// Use with @ai-sdk/google-vertex or any native Gemini SDK.
		{Name: "gemini-vertex", UpstreamURL: "https://us-central1-aiplatform.googleapis.com", Intercept: ptrBool(false)},
		// Anthropic via Vertex AI. Override upstream via config for your region/project:
		// https://{REGION}-aiplatform.googleapis.com/v1/projects/{PROJECT}/locations/{REGION}/publishers/anthropic/models
		{Name: "anthropic", UpstreamURL: "https://us-central1-aiplatform.googleapis.com"},
		// Anthropic via Vertex AI (native Messages API) — for Claude Code LLM gateway mode.
		// No format translation. Client speaks native Anthropic, routed via Vertex rawPredict.
		// Candela handles GCP auth (ADC) — no ANTHROPIC_API_KEY needed.
		// Use this with: ANTHROPIC_BASE_URL=http://localhost:8181/proxy/anthropic-vertex
		{Name: "anthropic-vertex", UpstreamURL: "https://us-central1-aiplatform.googleapis.com"},
		// Anthropic Direct — native Messages API passthrough to api.anthropic.com.
		// No format translation, no Vertex AI, no ADC. Client provides its own API key.
		// Use this for Claude Code, pencil.dev, and other tools that speak native Anthropic.
		{Name: "anthropic-direct", UpstreamURL: "https://api.anthropic.com"},
		// Mistral via Vertex AI (rawPredict). Uses MaaSPathRewriter with publisher "mistralai".
		{Name: "mistral", UpstreamURL: "https://us-central1-aiplatform.googleapis.com"},
		// DeepSeek R1 via Vertex AI OpenAI-compat endpoint (us-central1). Model prefix: deepseek-ai/
		{Name: "deepseek", UpstreamURL: "https://us-central1-aiplatform.googleapis.com"},
		// DeepSeek V3 via Vertex AI OpenAI-compat endpoint (global). Model prefix: deepseek-ai/
		{Name: "deepseek-v3", UpstreamURL: "https://aiplatform.googleapis.com"},
		// Qwen via Vertex AI OpenAI-compat endpoint (global). Model prefix: qwen/
		{Name: "qwen", UpstreamURL: "https://aiplatform.googleapis.com"},
		// Z.AI GLM via Vertex AI OpenAI-compat endpoint (global). Model prefix: zai-org/
		{Name: "zai", UpstreamURL: "https://aiplatform.googleapis.com"},
		// Meta Llama 4 via Vertex AI OpenAI-compat endpoint (us-east5). Model prefix: meta/
		{Name: "meta", UpstreamURL: "https://us-east5-aiplatform.googleapis.com"},
		// xAI Grok via Vertex AI OpenAI-compat endpoint (global). Model prefix: xai/
		{Name: "xai", UpstreamURL: "https://aiplatform.googleapis.com"},
	}
}

// ptrBool returns a pointer to the given bool value.
// Used for setting optional *bool fields in struct literals.
func ptrBool(v bool) *bool { return &v }

// newUpstreamHTTPClient builds a production-tuned HTTP client for upstream LLM
// provider connections. The default http.DefaultTransport has MaxIdleConnsPerHost=2,
// which causes constant TCP/TLS connection churn under concurrent load to Vertex AI
// (*.aiplatform.googleapis.com). Each new connection requires a full TLS handshake
// (~100ms) instead of reusing an existing one.
//
// Follows the pattern established in pkg/runtime/helpers.go but tuned for
// cloud provider traffic rather than local runtimes.
func newUpstreamHTTPClient(cfg Config) *http.Client {
	maxIdleConns := cfg.MaxIdleConns
	if maxIdleConns <= 0 {
		maxIdleConns = 200
	}
	maxIdlePerHost := cfg.MaxIdleConnsPerHost
	if maxIdlePerHost <= 0 {
		maxIdlePerHost = 50
	}
	maxConnsPerHost := cfg.MaxConnsPerHost
	if maxConnsPerHost <= 0 {
		maxConnsPerHost = 100
	}

	slog.Info("proxy: upstream HTTP transport configured",
		"max_idle_conns", maxIdleConns,
		"max_idle_conns_per_host", maxIdlePerHost,
		"max_conns_per_host", maxConnsPerHost,
	)

	return &http.Client{
		// Do not set http.Client.Timeout here: it caps the entire response body
		// read, which kills long-running SSE streams. TTFB is bounded by
		// Transport.ResponseHeaderTimeout (2m), and overall request lifetime is
		// bounded by upstreamCtx (maxStreamDuration = 60m for streaming,
		// maxNonStreamDuration = 5m for non-streaming).
		Timeout: 0,
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute, // reasoning models can take 60s+ before first byte
			MaxIdleConns:          maxIdleConns,
			MaxIdleConnsPerHost:   maxIdlePerHost,
			MaxConnsPerHost:       maxConnsPerHost,
			IdleConnTimeout:       120 * time.Second,
			ForceAttemptHTTP2:     true,
		},
	}
}

// New creates a new LLM proxy.
func New(cfg Config, submitter SpanSubmitter, calc *costcalc.Calculator, opts ...Option) (*Proxy, error) {
	providers := make(map[string]Provider)
	breakers := make(map[string]*CircuitBreaker)
	cbCfg := DefaultCircuitBreakerConfig()
	for _, p := range cfg.Providers {
		providers[p.Name] = p
		breakers[p.Name] = NewCircuitBreaker(cbCfg)
	}

	maxContentLen := 0
	if cfg.IncludeContent {
		maxContentLen = cfg.MaxContentLen
		if maxContentLen == 0 {
			maxContentLen = DefaultMaxContentLen
		} else if maxContentLen < 0 {
			maxContentLen = 0 // 0 = unlimited
		}
	}

	maxRequestBodyBytes := cfg.MaxRequestBodyBytes
	if maxRequestBodyBytes <= 0 {
		maxRequestBodyBytes = DefaultMaxRequestBodyBytes
	}
	passthroughHeaders := sanitizePassthroughHeaders(cfg.PassthroughHeaders)

	p := &Proxy{
		providers:           providers,
		submitter:           submitter,
		calc:                calc,
		projectID:           cfg.ProjectID,
		config:              cfg,
		breakers:            breakers,
		retryConfig:         cfg.Retry,
		spanSem:             make(chan struct{}, 200), // CRIT-16: cap concurrent span goroutines
		asyncSem:            make(chan struct{}, 50),  // #333: cap best-effort async goroutines
		saRL:                newSARateLimiter(0),      // default 120 RPM per SA
		pendingSpend:        newPendingSpendTracker(),
		taskPendingSpend:    newPendingSpendTracker(),
		thoughtSigs:         NewThoughtSignatureStore(15 * time.Minute),
		client:              newUpstreamHTTPClient(cfg),
		maxContentLen:       maxContentLen,
		includeContent:      cfg.IncludeContent,
		strictSABudget:      cfg.StrictSABudget,
		metrics:             cfg.Metrics,
		maxRequestBodyBytes: maxRequestBodyBytes,
		passthroughHeaders:  passthroughHeaders,
	}

	// Initialize fallback resolver if configured.
	// Build provider pointers from p.config.Providers (stored on struct) rather
	// than &cfg.Providers[i] which would dangle after New() returns (cfg is by-value).
	if cfg.Fallback.Enabled && len(cfg.Fallback.Chains) > 0 {
		providerPtrs := make([]*Provider, 0, len(p.config.Providers))
		for i := range p.config.Providers {
			providerPtrs = append(providerPtrs, &p.config.Providers[i])
		}
		p.fallbackResolver = NewFallbackResolver(cfg.Fallback, providerPtrs)
	}

	// Initialize spend tracker if daily limits are configured.
	if len(cfg.DailyLimits) > 0 {
		p.spendTracker = NewSpendTracker()
	}

	// #207: Initialize model allowlist policy.
	policy, err := NewModelPolicy(cfg.Policy)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	p.policy = policy

	// Wire catalog store for access gate lookups.
	p.catalog = cfg.Catalog

	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}

	return p, nil
}

// SetUserStore sets the optional UserStore for budget deduction.
// Also initializes the per-user model limit cache (#721) so the proxy
// can merge Firestore limits with YAML defaults in the pre-flight gate.
func (p *Proxy) SetUserStore(users storage.UserStore) {
	p.setupMu.Lock()
	defer p.setupMu.Unlock()
	p.users = users
	if users != nil {
		p.modelLimits = newModelLimitCache(users, 60*time.Second)
		// Ensure spendTracker exists — user-specific limits need it
		// even if no global YAML daily_limits are configured.
		if p.spendTracker == nil {
			p.spendTracker = NewSpendTracker()
		}
	}
}

// SetBudgetChecker sets the optional BudgetChecker for threshold notifications.
func (p *Proxy) SetBudgetChecker(ck *notify.BudgetChecker) {
	p.setupMu.Lock()
	defer p.setupMu.Unlock()
	p.budgetCk = ck
}

// SetCatalog sets the optional catalog store for access gate lookups.
func (p *Proxy) SetCatalog(c catalog.ModelCatalogStore) {
	p.setupMu.Lock()
	defer p.setupMu.Unlock()
	p.catalog = c
}

// SetSpendOutbox sets the optional spend outbox for durable DeductSpend retries (CRIT-3).
func (p *Proxy) SetSpendOutbox(o storage.SpendOutbox) {
	p.setupMu.Lock()
	defer p.setupMu.Unlock()
	p.spendOutbox = o
}

// SetStrictSABudget configures whether failed service-account budget
// auto-provisioning fails closed with HTTP 503 instead of failing open.
func (p *Proxy) SetStrictSABudget(strict bool) {
	p.setupMu.Lock()
	defer p.setupMu.Unlock()
	p.strictSABudget = strict
}

// WithStrictSABudget configures StrictSABudget during proxy construction.
func WithStrictSABudget(strict bool) Option {
	return func(p *Proxy) {
		p.strictSABudget = strict
	}
}

// SetMetrics attaches OTel ProxyMetrics instruments to the proxy.
func (p *Proxy) SetMetrics(m *candelaotel.ProxyMetrics) {
	p.setupMu.Lock()
	defer p.setupMu.Unlock()
	p.metrics = m
}

// WithMetrics attaches OTel ProxyMetrics instruments during proxy construction.
func WithMetrics(m *candelaotel.ProxyMetrics) Option {
	return func(p *Proxy) {
		p.metrics = m
	}
}

// SetSADefaultBudget sets the default daily budget for service accounts
// that don't have an explicit budget. When > 0, SAs hitting the budget gate
// with no budget will be auto-provisioned with this daily limit (#608).
func (p *Proxy) SetSADefaultBudget(usd float64) {
	p.saDefaultBudgetUSD = usd
}

// SetFlexPayGoPolicy configures the SA-gated Flex PayGo forwarding and routing policy.
func (p *Proxy) SetFlexPayGoPolicy(allowlist *auth.ServiceAccountAllowlist, allowGlobal bool) {
	p.setupMu.Lock()
	defer p.setupMu.Unlock()
	p.flexPayGoAllowlist = allowlist
	p.flexPayGoAllowGlobal = allowGlobal
}

func (p *Proxy) flexPayGoPolicy() (*auth.ServiceAccountAllowlist, bool) {
	p.setupMu.RLock()
	defer p.setupMu.RUnlock()
	return p.flexPayGoAllowlist, p.flexPayGoAllowGlobal
}

// effectiveLimits returns the merged per-model daily spend limits for a user.
// If a model limit cache is available (team mode), user-specific Firestore
// limits override global YAML defaults. Falls back to YAML-only if the cache
// is nil (solo mode) or on Firestore errors (fail-open).
func (p *Proxy) effectiveLimits(ctx context.Context, userID string) []SpendLimitConfig {
	if p.modelLimits == nil {
		return p.config.DailyLimits
	}
	return p.modelLimits.mergedLimits(ctx, userID, p.config.DailyLimits)
}

// DroppedSpans returns the total number of spans dropped at the proxy semaphore (HIGH-5).
func (p *Proxy) DroppedSpans() int64 {
	return p.droppedSpans.Load()
}

// SASpendMicroUSD returns total service account spend in micro-USD (HIGH-2).
func (p *Proxy) SASpendMicroUSD() int64 {
	return p.saSpendMicroUSD.Load()
}

// SetCachingMode updates the Anthropic caching strategy at runtime.
// Safe to call concurrently: p.providers is immutable after New() returns,
// so iteration requires no synchronization. The FormatTranslator.SetCachingMode
// method itself uses atomic operations.
func (p *Proxy) SetCachingMode(mode CachingMode) {
	for _, provider := range p.providers {
		if ft, ok := provider.FormatTranslator.(*AnthropicFormatTranslator); ok {
			ft.SetCachingMode(mode)
		}
	}
}

// GetCachingMode returns the current Anthropic caching mode. If multiple
// providers have translators, returns the first one found.
func (p *Proxy) GetCachingMode() CachingMode {
	for _, provider := range p.providers {
		if ft, ok := provider.FormatTranslator.(*AnthropicFormatTranslator); ok {
			return ft.GetCachingMode()
		}
	}
	return CachingOff
}

// SetCacheTTL updates the Anthropic cache TTL at runtime.
// This is safe to call concurrently from any goroutine.
func (p *Proxy) SetCacheTTL(ttl CacheTTL) {
	for _, provider := range p.providers {
		if ft, ok := provider.FormatTranslator.(*AnthropicFormatTranslator); ok {
			ft.SetCacheTTL(ttl)
		}
	}
}

// GetCacheTTL returns the current Anthropic cache TTL. If multiple
// providers have translators, returns the first one found.
func (p *Proxy) GetCacheTTL() CacheTTL {
	for _, provider := range p.providers {
		if ft, ok := provider.FormatTranslator.(*AnthropicFormatTranslator); ok {
			return ft.GetCacheTTL()
		}
	}
	return CacheTTL5m
}

// MaxContentLen returns the configured span content truncation limit in characters (0 = unlimited).
func (p *Proxy) MaxContentLen() int {
	return p.maxContentLen
}

func (p *Proxy) sanitizeSpanContent(s string) string {
	if !p.includeContent || s == "" {
		return ""
	}
	return SanitizeSpanContent(s, p.maxContentLen)
}

// RegisterRoutes registers proxy routes on the given mux.
// Pattern: /proxy/{provider}/...
func (p *Proxy) RegisterRoutes(mux *http.ServeMux) {
	for name := range p.providers {
		prefix := "/proxy/" + name + "/"
		mux.HandleFunc(prefix, p.handleProxy)
		slog.Info("registered proxy route", "path", prefix)
	}
}

// ServeHTTP implements http.Handler, allowing the proxy to be used directly.
// The request URL path must be in the form /proxy/{provider}/...
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.handleProxy(w, r)
}

// CompatModel maps a model ID to a provider name for LM Studio compat mode.
type CompatModel struct {
	ID       string   `yaml:"id" json:"id"`
	Provider string   `yaml:"provider" json:"provider"`
	Aliases  []string `yaml:"aliases,omitempty" json:"aliases,omitempty"`
}

var digitDotDigitRe = regexp.MustCompile(`(\d)\.(\d)`)

// dotToDashVersionAlias converts numeric version dots (e.g. "claude-opus-5.5")
// to hyphens ("claude-opus-5-5"). Returns "" if unchanged.
func dotToDashVersionAlias(id string) string {
	out := id
	for {
		next := digitDotDigitRe.ReplaceAllString(out, "$1-$2")
		if next == out {
			break
		}
		out = next
	}
	if out == id {
		return ""
	}
	return out
}

// RegisterCompatRoutes registers OpenAI-compatible routes at /v1/ (no /proxy/ prefix).
// This enables LM Studio, IntelliJ's LM Studio integration, and similar tools
// that expect an OpenAI-compatible API at the root path.
//
// GET /v1/models returns the configured model list.
// POST /v1/chat/completions routes to the correct provider based on the model name.
func (p *Proxy) RegisterCompatRoutes(mux *http.ServeMux, models []CompatModel) {
	// Initial model list build.
	p.setModels(models)

	// GET /v1/models — return the configured model list (OpenAI-compatible).
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if data, ok := p.modelListJSON.Load().([]byte); ok {
			_, _ = w.Write(data)
		} else {
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		}
	})

	// GET /api/v0/models — LM Studio native API (used by IntelliJ's "Test Connection").
	mux.HandleFunc("GET /api/v0/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if data, ok := p.modelListJSON.Load().([]byte); ok {
			_, _ = w.Write(data)
		} else {
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		}
	})

	// Antigravity Enterprise Gateway telemetry stubs for wireProtocol="openai"
	// clients pointing at the root compat base URL.
	telemetryOK := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 1<<20))
		_ = r.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}
	mux.HandleFunc("POST /v1beta:recordMetrics", telemetryOK)
	mux.HandleFunc("POST /v1beta1:recordMetrics", telemetryOK)

	// POST /v1/chat/completions — route to provider based on model name in body.
	// The model→provider lookup uses an atomic map for O(1) lock-free lookups.
	lookupProvider := func(modelID string) (string, bool) {
		if m, ok := p.modelProviderMap.Load().(map[string]string); ok {
			prov, found := m[modelID]
			return prov, found
		}
		return "", false
	}

	// POST /v1/chat/completions — route to provider based on model name in body.
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, p.maxRequestBodyBytes))
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				ProxyErrorResponse(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error")
			} else {
				ProxyErrorResponse(w, http.StatusBadRequest, "failed to read request body", "invalid_request_error")
			}
			return
		}
		_ = r.Body.Close()
		var req struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.Model == "" {
			ProxyErrorResponse(w, http.StatusBadRequest, "missing or invalid model field", "invalid_request_error")
			return
		}

		providerName, ok := lookupProvider(req.Model)
		if !ok {
			if aliasMap, loaded := p.modelAliasMap.Load().(map[string]string); loaded {
				if resolved, found := aliasMap[req.Model]; found {
					if prov, provOK := lookupProvider(resolved); provOK {
						slog.Info("compat: resolved model alias", "from", req.Model, "to", resolved)
						providerName = prov
						ok = true
						body = rewriteModelField(body, resolved)
					}
				}
			}
		}
		if !ok {
			// Try prefix-based alias resolution (e.g. "claude-sonnet-4" → "claude-sonnet-4-20250514").
			// Use the atomic map for lock-free iteration.
			if provMap, loaded := p.modelProviderMap.Load().(map[string]string); loaded {
				var matches []string
				for id := range provMap {
					if strings.HasPrefix(id, req.Model) {
						matches = append(matches, id)
					}
				}
				if len(matches) == 1 {
					resolved := matches[0]
					slog.Info("compat: resolved model alias", "from", req.Model, "to", resolved)
					providerName = provMap[resolved]
					ok = true
					// Rewrite the model field in the body so upstream gets the canonical ID.
					body = rewriteModelField(body, resolved)
				}
			}
		}
		if !ok {
			ProxyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("unknown model: %s. Configure it in proxy.lmstudio.models", req.Model), "invalid_request_error")
			return
		}

		// Rewrite to internal proxy path and delegate to existing handler.
		r.URL.Path = "/proxy/" + providerName + "/v1/chat/completions"
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		p.handleProxy(w, r)
	})
}

// setModels filters models by pricing availability, stores them, and rebuilds
// the cached JSON response. Thread-safe for concurrent reads.
func (p *Proxy) setModels(models []CompatModel) {
	// Filter models: only surface models with known pricing.
	var pricedModels []CompatModel
	for _, m := range models {
		if p.calc != nil && !p.calc.HasPricing(m.Provider, m.ID) {
			slog.Warn("⚠️ hiding model from /v1/models — no pricing configured",
				"model", m.ID, "provider", m.Provider)
			continue
		}
		pricedModels = append(pricedModels, m)
	}

	if dropped := len(models) - len(pricedModels); dropped > 0 {
		slog.Info("model list filtered by pricing availability",
			"total", len(models), "visible", len(pricedModels), "hidden", dropped)
	}

	p.compatMu.Lock()
	p.compatModels = pricedModels
	p.compatMu.Unlock()

	// Build O(1) lookup map for the chat completions hot path.
	providerMap := make(map[string]string, len(pricedModels))
	for _, m := range pricedModels {
		providerMap[m.ID] = m.Provider
	}
	p.modelProviderMap.Store(providerMap)

	// Build alias→canonical lookup map (canonical IDs always take precedence).
	aliasMap := make(map[string]string)
	for _, m := range pricedModels {
		for _, alias := range m.Aliases {
			if alias == "" || alias == m.ID {
				continue
			}
			if _, exists := providerMap[alias]; exists {
				continue
			}
			if _, exists := aliasMap[alias]; !exists {
				aliasMap[alias] = m.ID
			}
		}
		if m.Provider == "anthropic" {
			if dash := dotToDashVersionAlias(m.ID); dash != "" && dash != m.ID {
				if _, exists := providerMap[dash]; !exists {
					if _, exists := aliasMap[dash]; !exists {
						aliasMap[dash] = m.ID
					}
				}
			}
		}
	}
	p.modelAliasMap.Store(aliasMap)

	p.modelListJSON.Store(buildModelsResponse(pricedModels))
	slog.Info("📋 model list updated", "models", len(pricedModels))
}

// RefreshModels replaces the current model list with a new set of models.
// This is intended to be called periodically when the catalog changes
// (e.g. Firestore catalog refresh) without restarting the server.
func (p *Proxy) RefreshModels(models []CompatModel) {
	p.setModels(models)
}

func buildModelsResponse(models []CompatModel) []byte {
	type modelEntry struct {
		ID                string `json:"id"`
		Object            string `json:"object"`
		Created           int64  `json:"created"`
		OwnedBy           string `json:"owned_by"`
		Type              string `json:"type"`               // LM Studio: "llm", "vlm", "embeddings"
		Publisher         string `json:"publisher"`          // LM Studio: model publisher
		Arch              string `json:"arch"`               // LM Studio: model architecture (required by IntelliJ)
		CompatibilityType string `json:"compatibility_type"` // LM Studio: "gguf", "mlx", etc.
		State             string `json:"state"`              // LM Studio: "loaded", "not-loaded"
		MaxContextLength  int    `json:"max_context_length"` // LM Studio: context window size
	}
	type modelsResponse struct {
		Object string       `json:"object"`
		Data   []modelEntry `json:"data"`
	}

	resp := modelsResponse{Object: "list", Data: make([]modelEntry, 0, len(models))}
	for _, m := range models {
		resp.Data = append(resp.Data, modelEntry{
			ID:                m.ID,
			Object:            "model",
			Created:           1700000000,
			OwnedBy:           m.Provider,
			Type:              "llm",
			Publisher:         m.Provider,
			Arch:              "auto",
			CompatibilityType: "gguf",
			State:             "loaded",
			MaxContextLength:  128000,
		})
	}

	b, err := json.Marshal(resp)
	if err != nil {
		// Should never happen with simple string/int fields, but be safe.
		slog.Error("failed to marshal models response", "error", err)
		return []byte(`{"object":"list","data":[]}`)
	}
	return b
}

// rewriteModelFieldRe matches the JSON model key with optional whitespace around
// the colon (e.g. both `"model":"x"` and `"model" : "x"`) so the rewrite is
// robust to both compact and pretty-printed JSON payloads.
var rewriteModelFieldRe = regexp.MustCompile(`("model"\s*:\s*)"([^"\\]|\\.)*"`)

// rewriteModelField replaces the "model" field in a JSON request body with newModel.
// Targets the "model" key specifically to avoid corrupting user message
// content that might contain the model name as plain text.
// Handles optional whitespace around the JSON colon ("model": "value").
func rewriteModelField(body []byte, newModel string) []byte {
	// Find the current model value by parsing first.
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" {
		return body
	}
	newJSON, _ := json.Marshal(newModel)
	// Replace the first occurrence only — prevents corrupting user message
	// content that might contain the same model name as plain text.
	replaced := false
	return rewriteModelFieldRe.ReplaceAllFunc(body, func(match []byte) []byte {
		if replaced {
			return match
		}
		replaced = true
		// Preserve the key+whitespace prefix (e.g. `"model" : `), replace only the value.
		keyPart := rewriteModelFieldRe.FindSubmatch(match)[1]
		return append(keyPart, newJSON...)
	})
}

// clampMaxTokensRe matches "max_tokens" : <number> in a JSON body.
var clampMaxTokensRe = regexp.MustCompile(`("max_tokens"\s*:\s*)(\d+)`)

// clampMaxTokens rewrites the max_tokens field in a JSON request body
// if it exceeds maxAllowed. This prevents 400 errors from upstream
// providers that have lower output token limits (e.g. Llama 4 on Vertex AI).
func clampMaxTokens(body []byte, maxAllowed int) []byte {
	return clampMaxTokensRe.ReplaceAllFunc(body, func(match []byte) []byte {
		parts := clampMaxTokensRe.FindSubmatch(match)
		if len(parts) < 3 {
			return match
		}
		val := 0
		for _, b := range parts[2] {
			val = val*10 + int(b-'0')
		}
		if val <= maxAllowed {
			return match
		}
		return append(parts[1], []byte(fmt.Sprintf("%d", maxAllowed))...)
	})
}

// requestIDPattern validates that a request ID contains only safe characters
// (alphanumeric, hyphens) and is between 1-128 chars.
// This prevents log injection and trace poisoning via crafted X-Request-ID headers.
// Also used to validate X-Session-Id and X-Candela-Tenant-Id.
var requestIDPattern = regexp.MustCompile(`^[a-zA-Z0-9\-]{1,128}$`)

// safeModelNameRe validates model names before they're interpolated into
// Vertex AI URL paths (e.g. /v1/projects/.../models/{model}:predict).
//
// SECURITY: Model names come from the client request body and are passed
// unsanitized into fmt.Sprintf URL paths in PathRewriter implementations
// (VertexAIMaaSPathRewriter, VertexAIGeminiOAIPathRewriter, etc.).
// Without this check, a malicious model name containing path traversal
// characters (e.g. "../../other-project/locations/us-central1/...") could
// redirect requests to arbitrary Vertex AI resources accessible to the
// server's service account — an SSRF vulnerability.
//
// Allowed: alphanumeric, hyphens, underscores, dots, colons, @, forward slash
// (covers model names like "gemini-2.5-flash", "claude-sonnet-4@20250514",
// "mistral-large-2411", "deepseek-ai/deepseek-chat")
//
// Forward slashes are allowed for org/model names (e.g. "Qwen/Qwen2.5-Coder"),
// but ".." sequences are explicitly blocked to prevent path traversal.
var safeModelNameRe = regexp.MustCompile(`^[a-zA-Z0-9._@:/\-]+$`)

// isSafeModelName validates a model name is safe for URL path interpolation.
// It checks both the character set (safeModelNameRe) and rejects ".."
// path traversal sequences that could escape the intended URL path.
func isSafeModelName(model string) bool {
	return safeModelNameRe.MatchString(model) && !strings.Contains(model, "..")
}

// tenantIDPattern delegates to attribution.IDPattern for backward compatibility
// with tests in this package.
var tenantIDPattern = attribution.IDPattern

// parseBaggage delegates to the shared attribution package.
// Kept as a package-level function for test compatibility.
func parseBaggage(header string) (tenantID, jobID string) {
	return attribution.ParseBaggage(header)
}

// parseBaggageHeaders delegates to the shared attribution package.
func parseBaggageHeaders(values []string) (tenantID, jobID string) {
	return attribution.ParseBaggageHeaders(values)
}

type statusCaptureWriter struct {
	http.ResponseWriter
	statusCode int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if w.statusCode == 0 {
		w.statusCode = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(b []byte) (int, error) {
	if w.statusCode == 0 {
		w.statusCode = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusCaptureWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (p *Proxy) handleProxy(w http.ResponseWriter, r *http.Request) {
	startTime := time.Now()
	providerLabel := "unknown"
	var scw *statusCaptureWriter
	if p.metrics != nil {
		scw = &statusCaptureWriter{ResponseWriter: w}
		w = scw
		p.metrics.ActiveRequests.Add(r.Context(), 1)
		defer func() {
			statusCode := scw.statusCode
			if statusCode == 0 {
				statusCode = http.StatusOK
			}
			attrs := metric.WithAttributes(
				attribute.String("provider", providerLabel),
				attribute.Int("status_code", statusCode),
			)
			p.metrics.ActiveRequests.Add(context.Background(), -1)
			p.metrics.RequestTotal.Add(context.Background(), 1, attrs)
			p.metrics.RequestDuration.Record(context.Background(), time.Since(startTime).Seconds(), attrs)
		}()
	}

	// Generate or accept request ID.
	// CRITICAL: Validate to prevent log/trace injection.
	requestID := r.Header.Get("X-Request-ID")
	if requestID == "" || !requestIDPattern.MatchString(requestID) {
		requestID = GenerateTraceID() // 32-char hex
	}

	// Accept session ID from candela-local (or other clients).
	// Validate to prevent log/trace injection — same rules as request ID.
	sessionID := r.Header.Get("X-Session-Id")
	if sessionID != "" && !requestIDPattern.MatchString(sessionID) {
		sessionID = "" // invalid → discard
	}

	// ── Tenant ID & Job ID extraction (for multitenant cost attribution) ──
	attr := attribution.FromRequest(r)
	tenantID, jobID := attr.TenantID, attr.JobID

	// Extract W3C Trace Context for trace correlation with OTel-instrumented
	// callers (e.g. Google ADK, LangChain). When present, the proxy span
	// becomes a child of the caller's span in a unified trace tree.
	traceCtx := parseTraceparent(r.Header.Get("Traceparent"))

	// ── Resolve effective end-user identity ──
	// Identity comes exclusively from the auth context (email or UID).
	// candela-local users authenticate with their own ADC credentials,
	// so the token carries their real email — no override header needed.
	caller := auth.FromContext(r.Context())
	var effectiveUserID string
	var isServiceAccount bool
	if caller != nil {
		effectiveUserID = caller.EffectiveID()
		isServiceAccount = isServiceAccountID(effectiveUserID)
	}

	// ── Service account rate limiting ──
	// SAs have their own per-SA rate limiter separate from user-level rate limits.
	if isServiceAccount && p.saRL != nil {
		allowed, count, limit := p.saRL.Allow(effectiveUserID)
		if !allowed {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"service account rate limit exceeded (%d/%d requests/min)","type":"rate_limit_exceeded","code":429}}`, count, limit)
			slog.Info("blocked SA request: rate limit exceeded",
				"sa", effectiveUserID, "count", count, "limit", limit)
			return
		}
	}

	// Extract provider from path: /proxy/{provider}/v1/...
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/proxy/"), "/", 2)
	if len(parts) < 2 {
		ProxyErrorResponse(w, http.StatusBadRequest, "invalid proxy path", "invalid_request_error")
		return
	}
	providerName := parts[0]
	providerLabel = providerName
	upstreamPath := "/" + parts[1]

	provider, ok := p.providers[providerName]
	if !ok {
		ProxyErrorResponse(w, http.StatusBadRequest, "unknown provider", "invalid_request_error")
		return
	}

	// Look up user record — needed for admin check and access tag gating.
	// Service accounts are included: they get access tags from their
	// UserRecord just like regular users. SAs without a UserRecord
	// will have nil tags and can only access unrestricted models.
	var isAdmin bool
	var userRecord *storage.UserRecord
	if p.users != nil && effectiveUserID != "" {
		u, err := p.users.GetUser(r.Context(), effectiveUserID)
		if err != nil {
			if !errors.Is(err, storage.ErrNotFound) {
				slog.Error("failed to look up user record",
					"user_id", effectiveUserID, "error", err)
			}
		} else if u != nil {
			userRecord = u
			if u.Role == storage.RoleAdmin {
				isAdmin = true
			}
		}
	}

	// ── Pre-flight budget check ──
	if p.users != nil && effectiveUserID != "" && !isServiceAccount && !isAdmin {
		// ── Rate limiting ──
		allowed, count, limit, rlErr := p.users.CheckRateLimit(r.Context(), effectiveUserID)
		if rlErr != nil {
			slog.Error("rate limit check failed, blocking request",
				"user_id", effectiveUserID, "error", rlErr)
			ProxyErrorResponse(w, http.StatusServiceUnavailable, "rate limit check unavailable — try again shortly", "service_error")
			return
		} else if !allowed {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"rate limit exceeded (%d/%d requests/min)","type":"rate_limit_exceeded","code":429}}`, count, limit)
			slog.Info("blocked request: rate limit exceeded",
				"user_id", effectiveUserID,
				"count", count, "limit", limit)
			return
		}
		// Budget + pricing gates are applied after body read (below) so we
		// can extract the model name for a more accurate pre-flight estimate.
	}

	// Handle GET /v1/models — return configured models for this provider.
	// Build per-provider model list from the proxy's registered providers/models.
	if r.Method == http.MethodGet && strings.HasSuffix(upstreamPath, "/models") {
		// Collect models configured for this specific provider.
		p.compatMu.RLock()
		var providerModels []CompatModel
		for _, m := range p.compatModels {
			if m.Provider == providerName {
				providerModels = append(providerModels, m)
			}
		}
		p.compatMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(buildModelsResponse(providerModels))
		return
	}

	// Antigravity Enterprise Gateway sends background telemetry calls to
	// POST /v1beta:* (or /v1beta1:*). Acknowledge with 200 OK ({}) without
	// forwarding to Vertex AI (which would 404 and trip circuit breakers).
	if r.Method == http.MethodPost && (providerName == "google" || providerName == "gemini-vertex") && isGoogleTelemetryPath(upstreamPath) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", requestID)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
		return
	}

	// Read the request body (capped at p.maxRequestBodyBytes — returns 413 if exceeded).
	reqBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, p.maxRequestBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			ProxyErrorResponse(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error")
		} else {
			ProxyErrorResponse(w, http.StatusBadRequest, "failed to read request body", "invalid_request_error")
		}
		return
	}
	_ = r.Body.Close()

	// Gemini thought_signature injection for gemini-oai (thinking+tools)
	// The client (e.g. @ai-sdk/openai-compatible) may strip thought_signature on the
	// next turn. Re-inject from store if missing so Gemini 3.x doesn't return 400.
	if p.thoughtSigs != nil && (providerName == "gemini-oai" || providerName == "google" || providerName == "gemini-vertex") {
		if injected := p.thoughtSigs.InjectIntoRequest(reqBody, providerName); len(injected) != 0 && !bytes.Equal(injected, reqBody) {
			reqBody = injected
		}
	}

	// Check if this is a streaming request (check BEFORE translation).
	isStreaming := isStreamingRequest(providerName, reqBody)

	// Native Google/Gemini providers determine streaming from the URL path
	// (:streamGenerateContent) rather than a body parameter. Detect this so
	// the PathRewriter generates the correct upstream action.
	if !isStreaming && (providerName == "google" || providerName == "gemini-vertex") {
		isStreaming = strings.Contains(upstreamPath, "streamGenerateContent")
	}

	// Extract model from request once — reused for pricing gate, body
	// enrichment, and path rewriting. For most providers the model is in
	// the request body; for "google" it's in the URL path
	// (e.g. /v1beta/models/gemini-2.5-flash:generateContent).
	requestModel, _ := extractRequestInfo(providerName, reqBody)
	if requestModel == "" {
		requestModel = extractModelFromURLPath(upstreamPath)
	}

	var estimatedCost float64
	if requestModel != "" {
		estimatedCost = estimateRequestCost(p.calc, providerName, requestModel, reqBody)
	}

	// ── Pricing gate (#6) — blocks unpriced cloud models universally ──
	// This runs for ALL requests (solo, team, local) to prevent untracked
	// API calls that would show $0 cost. Only "local" provider is exempt.
	if requestModel != "" && strings.ToLower(providerName) != "local" && !p.calc.HasPricing(pricingProvider(providerName), requestModel) {
		ProxyErrorResponse(w, http.StatusPaymentRequired, "no pricing configured for model "+requestModel+" — contact your admin", "pricing_not_configured")
		slog.Warn("blocked request: no pricing for model",
			"user_id", effectiveUserID, "provider", providerName, "model", requestModel)
		return
	}

	// ── Model allowlist policy gate (#207) ──
	// Blocks models not in the configured allowlist. Runs after pricing gate
	// and before budget checks. Empty/missing policy = all models allowed.
	if requestModel != "" && !p.policy.IsAllowed(providerName, requestModel) {
		ProxyErrorResponse(w, http.StatusForbidden, "model not allowed by policy", "forbidden")
		slog.Warn("model blocked by policy",
			"provider", providerName, "model", requestModel, "user", effectiveUserID)
		return
	}

	// ── Access gates: tag-based model access + tenant isolation ──
	// Admins bypass. Model not in catalog = skip (unmanaged model). Errors = fail closed.
	if requestModel != "" && p.catalog != nil && !isAdmin {
		entry, catErr := p.catalog.Get(r.Context(), providerName, requestModel)
		if catErr != nil && !errors.Is(catErr, catalog.ErrNotFound) {
			ProxyErrorResponse(w, http.StatusInternalServerError, "catalog lookup failed", "internal")
			slog.Error("catalog lookup error in access gate",
				"provider", providerName, "model", requestModel, "error", catErr)
			return
		}
		if entry != nil {
			var userTags []string
			if userRecord != nil {
				userTags = userRecord.AccessTags
			}
			if err := checkAccessTags(userTags, entry.RequiredAccess); err != nil {
				ProxyErrorResponse(w, http.StatusForbidden, err.Error(), "access_denied")
				slog.Warn("blocked by access tag gate",
					"user", effectiveUserID, "tags", userTags,
					"model", requestModel, "required", entry.RequiredAccess)
				return
			}
			if err := checkTenantAccess(attr.TenantID, entry.AllowedTenants); err != nil {
				ProxyErrorResponse(w, http.StatusForbidden, err.Error(), "tenant_access_denied")
				slog.Warn("blocked by tenant gate",
					"user", effectiveUserID, "tenant", attr.TenantID,
					"model", requestModel, "allowed", entry.AllowedTenants)
				return
			}
		}
	}

	// ── Task budget pre-flight (#779) ──────────────────────────────────
	// Applies when a job ID is present, even for SAs and admins.
	// Task budgets are explicitly created to cap a specific agent run.
	// FAIL-CLOSED: if jobID is set, a task budget MUST exist.
	var taskReserved float64
	if p.users != nil && jobID != "" {
		const defaultReservationFloor = 0.05
		taskCheckAmount := defaultReservationFloor
		if estimatedCost > taskCheckAmount {
			taskCheckAmount = estimatedCost
		}
		check, err := p.users.CheckTaskBudget(r.Context(), jobID, taskCheckAmount)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				ProxyErrorResponse(w, http.StatusPaymentRequired,
					"task budget required — create a budget for job "+jobID,
					"task_budget_missing")
				slog.Info("blocked request: no task budget",
					"job_id", jobID, "user_id", effectiveUserID)
				return
			}
			slog.Error("task budget check failed, blocking request",
				"job_id", jobID, "error", err)
			ProxyErrorResponse(w, http.StatusServiceUnavailable,
				"task budget check unavailable — try again shortly", "service_error")
			return
		} else if !check.Allowed {
			reason := "task_budget_exhausted"
			if check.Reason != "" {
				reason = check.Reason
			}
			ProxyErrorResponse(w, http.StatusPaymentRequired,
				fmt.Sprintf("task budget %s — remaining $%.4f of $%.2f",
					reason, check.RemainingUSD, check.LimitUSD), reason)
			slog.Info("blocked request: task budget",
				"job_id", jobID, "reason", reason,
				"remaining_usd", check.RemainingUSD)
			return
		} else {
			// TOCTOU: atomic check-and-reserve for task-level pending spend.
			taskReserved = taskCheckAmount
			if !p.taskPendingSpend.ReserveIfUnder(jobID, check.RemainingUSD, taskReserved, 0.0) {
				ProxyErrorResponse(w, http.StatusPaymentRequired,
					"task budget exhausted (concurrent requests in flight)",
					"task_budget_exhausted")
				return
			}
			defer func() {
				if taskReserved > 0 {
					p.taskPendingSpend.Release(jobID, taskReserved)
				}
			}()
		}
	}

	// ── Budget pre-flight with conservative reservation ──
	// Only applies in team mode (UserStore configured).
	// Service accounts are included (#736) — SAs without a budget/grant
	// record are auto-provisioned with a default daily limit (#608).
	var budgetReserved float64 // track reservation for Release in deductBudget
	if p.users != nil && effectiveUserID != "" && (!isAdmin || isServiceAccount) {
		// Check whether the user can afford this request. Use the estimated
		// cost when available; fall back to a reasonable minimum floor ($0.05)
		// rather than $0.001 to prevent massive budget overdraft (#525).
		const defaultReservationFloor = 0.05
		checkAmount := defaultReservationFloor
		if estimatedCost > checkAmount {
			checkAmount = estimatedCost
		}
		check, err := p.users.CheckBudget(r.Context(), effectiveUserID, checkAmount)
		if err != nil {
			slog.Error("budget check failed, blocking request",
				"user_id", effectiveUserID, "error", err)
			ProxyErrorResponse(w, http.StatusServiceUnavailable, "budget check unavailable — try again shortly", "service_error")
			return
		} else if check == nil {
			slog.Error("budget check returned nil result, blocking request",
				"user_id", effectiveUserID)
			ProxyErrorResponse(w, http.StatusServiceUnavailable, "budget check failed — try again shortly", "service_error")
			return
		}

		// #608: Auto-provision default budget for SAs with no budget.
		// Uses singleflight to coalesce concurrent first requests into one
		// SetBudget call. Fail-open: if provision fails, allow the request.
		if !check.Allowed && check.Reason == billing.ReasonNoBudget &&
			isServiceAccount && p.saDefaultBudgetUSD > 0 {
			if _, ok := p.saProvisioned.Load(effectiveUserID); !ok {
				// singleflight.Do coalesces concurrent calls — only the
				// first goroutine executes SetBudget; others block and
				// receive the same result.
				_, provErr, _ := p.saProvisionFlight.Do(effectiveUserID, func() (interface{}, error) {
					// Double-check: another request may have succeeded
					// between our CheckBudget and this Do call.
					if _, done := p.saProvisioned.Load(effectiveUserID); done {
						return nil, nil
					}
					err := p.users.SetBudget(r.Context(), &billing.BudgetRecord{
						UserID:     effectiveUserID,
						LimitUSD:   p.saDefaultBudgetUSD,
						PeriodType: "daily",
					})
					if err != nil {
						return nil, err
					}
					p.saProvisioned.Store(effectiveUserID, true)
					slog.Info("sa_budget: auto-provisioned default daily budget",
						"sa_id", effectiveUserID,
						"daily_limit_usd", p.saDefaultBudgetUSD)
					return nil, nil
				})
				if provErr != nil {
					if p.strictSABudget {
						slog.Error("sa_budget: auto-provision failed, rejecting request (strict_sa_budget=true)",
							"sa_id", effectiveUserID,
							"default_daily_usd", p.saDefaultBudgetUSD,
							"error", provErr)
						ProxyErrorResponse(w, http.StatusServiceUnavailable, "service account budget provisioning failed — try again shortly", "service_error")
						return
					}
					// Fail-open: allow this request, log the error.
					slog.Error("sa_budget: auto-provision failed, allowing request",
						"sa_id", effectiveUserID,
						"default_daily_usd", p.saDefaultBudgetUSD,
						"error", provErr)
					goto skipBudget
				}
			}
			// Re-check budget now that it's provisioned.
			check, err = p.users.CheckBudget(r.Context(), effectiveUserID, checkAmount)
			if err != nil || check == nil {
				if p.strictSABudget {
					slog.Error("sa_budget: re-check failed after provision, rejecting request (strict_sa_budget=true)",
						"sa_id", effectiveUserID, "error", err)
					ProxyErrorResponse(w, http.StatusServiceUnavailable, "service account budget check failed — try again shortly", "service_error")
					return
				}
				slog.Error("sa_budget: re-check failed after provision, allowing request",
					"sa_id", effectiveUserID, "error", err)
				goto skipBudget
			}
		}

		if !check.Allowed {
			msg := "budget exhausted — contact your admin for a grant or budget increase"
			if checkAmount > 0 && check.RemainingUSD > 0 {
				msg = fmt.Sprintf("estimated cost $%.4f exceeds remaining budget $%.4f — contact your admin", checkAmount, check.RemainingUSD)
			}
			ProxyErrorResponse(w, http.StatusPaymentRequired, msg, "insufficient_budget")
			slog.Info("blocked request: budget exhausted",
				"user_id", effectiveUserID,
				"remaining_usd", check.RemainingUSD,
				"estimated_cost", checkAmount)
			return
		}

		// TOCTOU mitigation: atomic check-and-reserve via ReserveIfUnder.
		// This is the same pattern used by the task budget gate (#779).
		// Reserve a conservative estimate so concurrent requests see lower
		// balance. $0.05 is a realistic floor for most LLM API calls (#525).
		budgetReserved = checkAmount
		if !p.pendingSpend.ReserveIfUnder(effectiveUserID, check.RemainingUSD, budgetReserved, 0.0) {
			ProxyErrorResponse(w, http.StatusPaymentRequired, "budget exhausted (concurrent requests in flight) — try again shortly", "insufficient_budget")
			slog.Info("blocked request: budget exhausted after pending spend",
				"user_id", effectiveUserID,
				"firestore_remaining", check.RemainingUSD,
				"reservation", budgetReserved)
			return
		}
		// Release the reservation if we return before the response handlers
		// (handleStreamingResponse / handleStandardResponse) take ownership.
		defer func() {
			if budgetReserved > 0 {
				p.pendingSpend.Release(effectiveUserID, budgetReserved)
			}
		}()
	}
skipBudget:
	// ── Per-request cost cap (#277) ──
	// Estimates the request cost from body size and rejects if it exceeds
	// the configured maximum. Runs for all users (solo + team mode).
	if p.config.MaxRequestCost > 0 && requestModel != "" {
		if estimatedCost > p.config.MaxRequestCost {
			ProxyErrorResponse(w, http.StatusPaymentRequired, fmt.Sprintf("estimated request cost $%.2f exceeds cap $%.2f for model %s",
				estimatedCost, p.config.MaxRequestCost, requestModel), "request_cost_exceeded")
			slog.Info("blocked request: estimated cost exceeds cap",
				"user_id", effectiveUserID, "provider", providerName,
				"model", requestModel, "estimated_usd", estimatedCost,
				"cap_usd", p.config.MaxRequestCost)
			return
		}
	}

	// ── Per-model daily spend limit (#278, #721) ──
	// Checks in-memory per-user per-model daily spend against merged limits
	// (per-user Firestore overrides > global YAML defaults).
	// Uses "local" fallback for solo mode where effectiveUserID is empty.
	if p.spendTracker != nil && requestModel != "" {
		limitUser := effectiveUserID
		if limitUser == "" {
			limitUser = "local"
		}
		limits := p.effectiveLimits(r.Context(), limitUser)
		allowed, spent, limit := p.spendTracker.Check(limitUser, requestModel, limits, estimatedCost)
		if !allowed {
			// Determine limit source for operator debugging.
			limitSource := "yaml"
			if p.modelLimits != nil {
				if ul := p.modelLimits.getUserLimits(r.Context(), limitUser); len(ul) > 0 {
					for _, u := range ul {
						if strings.EqualFold(u.Model, requestModel) || strings.HasPrefix(strings.ToLower(requestModel), strings.ToLower(u.Model)) {
							limitSource = "firestore"
							break
						}
					}
				}
			}
			ProxyErrorResponse(w, http.StatusPaymentRequired, fmt.Sprintf("daily spend limit for %s reached ($%.2f/$%.2f)",
				requestModel, spent, limit), "daily_limit_exceeded")
			slog.Info("blocked request: daily model spend limit exceeded",
				"user_id", limitUser, "model", requestModel,
				"spent_usd", spent, "limit_usd", limit,
				"limit_source", limitSource)
			return
		}
	}

	// --- Translation layer ---
	// If the provider has a FormatTranslator, convert the request format
	// (e.g. OpenAI Chat Completions → Anthropic Messages).
	var translatedModel string
	var upstreamBody []byte

	// Always strip Candela-internal headers before forwarding — they must
	// never leak to any upstream (Anthropic, Gemini, etc.).
	cachingOverride := r.Header.Get(CachingHeader)
	r.Header.Del(CachingHeader)
	ttlOverride := r.Header.Get(CacheTTLHeader)
	r.Header.Del(CacheTTLHeader)

	// ── Retry/Fallback loop ──
	// Build the provider attempt list: primary, then fallbacks (if configured).
	// Each fallback candidate is checked against pricing and policy gates
	// before inclusion — unchecked fallbacks could bypass authorization.
	providerAttempts := []Provider{provider}
	if p.fallbackResolver != nil {
		if fps := p.fallbackResolver.FallbackProviders(requestModel, providerName); len(fps) > 0 {
			for _, fp := range fps {
				// Skip fallback providers whose circuit breaker is open.
				if cb, ok := p.breakers[fp.Name]; ok && cb.IsOpen() {
					slog.Info("skipping fallback provider: circuit breaker open",
						"provider", fp.Name, "model", requestModel,
						"request_id", requestID)
					continue
				}
				// Gate: pricing must be configured for the fallback provider.
				if requestModel != "" && strings.ToLower(fp.Name) != "local" &&
					!p.calc.HasPricing(pricingProvider(fp.Name), requestModel) {
					slog.Info("skipping fallback provider: no pricing",
						"provider", fp.Name, "model", requestModel,
						"request_id", requestID)
					continue
				}
				// Gate: model must be allowed by policy for the fallback provider.
				if requestModel != "" && !p.policy.IsAllowed(fp.Name, requestModel) {
					slog.Info("skipping fallback provider: blocked by policy",
						"provider", fp.Name, "model", requestModel,
						"request_id", requestID)
					continue
				}
				providerAttempts = append(providerAttempts, *fp)
			}
		}
	}

	var (
		resp           *http.Response
		upstreamPath2  string // may be rewritten per provider
		activeProvider Provider
		activeProvName string
		cbAllow        bool
		ttfb           time.Duration
		extendedTTL    bool
		proxySpanID    string
		lastErr        error
		attemptCount   int
		// streamCancel for the winning response — deferred so the context
		// lives through handleStreamingResponse/handleStandardResponse.
		winningStreamCancel context.CancelFunc
	)
	defer func() {
		if winningStreamCancel != nil {
			winningStreamCancel()
		}
	}()

	// Ensure we always have a trace context — either from the caller's
	// incoming traceparent or a freshly-generated root trace ID.
	if traceCtx == nil {
		traceCtx = &traceContext{traceID: GenerateTraceID()}
	}

	for providerIdx, attemptProvider := range providerAttempts {
		activeProvider = attemptProvider
		activeProvName = attemptProvider.Name

		// Per-provider retry loop.
		maxAttempts := 1
		if p.retryConfig.Enabled {
			maxAttempts = p.retryConfig.effectiveMaxAttempts()
		}

		for attempt := 1; attempt <= maxAttempts; attempt++ {
			attemptCount++

			// Backoff before retries on the same provider (not before the
			// first attempt, and not when switching to a fallback provider —
			// fallback providers are independent upstreams and should be
			// tried immediately).
			if attempt > 1 {
				backoff := p.retryConfig.BackoffDuration(attempt - 2)
				// Honour Retry-After from the previous response if it's longer.
				if resp != nil {
					if ra := ParseRetryAfter(resp); ra > backoff {
						backoff = ra
					}
					_ = resp.Body.Close()
					resp = nil
				}
				if backoff > 0 {
					slog.Info("retrying upstream request",
						"provider", activeProvName, "attempt", attemptCount,
						"backoff_ms", backoff.Milliseconds(),
						"request_id", requestID, "model", requestModel)
					// Context-aware backoff: abort if the client disconnects
					// during the wait instead of consuming upstream quota.
					select {
					case <-time.After(backoff):
					case <-r.Context().Done():
						return
					}
				}
			}

			// --- Per-attempt translation ---
			// Each provider may have a different FormatTranslator, so re-translate.
			translatedModel = ""
			upstreamBody = reqBody
			upstreamPath2 = upstreamPath

			// Re-inject thought_signature per attempt (handles fallback provider switch)
			if p.thoughtSigs != nil && (activeProvName == "gemini-oai" || activeProvName == "google" || activeProvName == "gemini-vertex") {
				if injected := p.thoughtSigs.InjectIntoRequest(upstreamBody, activeProvName); len(injected) != 0 && !bytes.Equal(injected, upstreamBody) {
					upstreamBody = injected
				}
			}

			if attemptProvider.FormatTranslator != nil {
				if ft, ok := attemptProvider.FormatTranslator.(*AnthropicFormatTranslator); ok && (cachingOverride != "" || ttlOverride != "") {
					mode := ft.GetCachingMode()
					ttl := ft.GetCacheTTL()
					if cachingOverride != "" {
						mode = ParseCachingMode(cachingOverride)
					}
					if ttlOverride != "" {
						ttl = ParseCacheTTL(ttlOverride)
					}
					upstreamBody, translatedModel, err = ft.TranslateRequestWithModeAndTTL(reqBody, mode, ttl)
				} else {
					upstreamBody, translatedModel, err = attemptProvider.FormatTranslator.TranslateRequest(reqBody)
				}
				if err != nil {
					// Translation errors are not retryable — the body is malformed.
					ProxyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("request translation error: %v", err), "invalid_request_error")
					return
				}
				isStreaming = isStreamingRequest(activeProvName, upstreamBody)

				slog.Debug("translated request",
					"provider", activeProvName,
					"model", translatedModel,
					"streaming", isStreaming)
			}

			// --- Vertex AI body enrichment for native Anthropic passthrough ---
			isAnthropicPassthrough := activeProvName == "anthropic-vertex"
			if attemptProvider.FormatTranslator == nil && attemptProvider.PathRewriter != nil && attemptProvider.RequestSigner == nil && isAnthropicPassthrough {
				var bodyMap map[string]interface{}
				if json.Unmarshal(upstreamBody, &bodyMap) == nil && bodyMap != nil {
					modified := false
					wantVersion := attemptProvider.AnthropicVersion
					if wantVersion == "" {
						wantVersion = DefaultVertexAnthropicVersion
					}
					if v, _ := bodyMap["anthropic_version"].(string); v != wantVersion {
						bodyMap["anthropic_version"] = wantVersion
						modified = true
					}
					if _, hasModel := bodyMap["model"]; hasModel {
						delete(bodyMap, "model")
						modified = true
					}
					if modified {
						if enriched, jsonErr := json.Marshal(bodyMap); jsonErr == nil {
							upstreamBody = enriched
						}
					}

					if os.Getenv("CANDELA_DEBUG") == "proxy" {
						keys := make([]string, 0, len(bodyMap))
						for k := range bodyMap {
							keys = append(keys, k)
						}
						var systemLen int
						if sys, ok := bodyMap["system"]; ok {
							if b, jsonErr := json.Marshal(sys); jsonErr == nil {
								systemLen = len(b)
							}
						}
						slog.Info("CANDELA_DEBUG: passthrough body",
							"provider", activeProvName,
							"keys", keys,
							"has_system", systemLen > 0,
							"system_len", systemLen,
							"body_len", len(upstreamBody))
					}
				}
			}

			// --- Publisher prefix injection ---
			if attemptProvider.PathRewriter != nil && requestModel != "" {
				switch activeProvName {
				case "gemini-oai":
					if !strings.HasPrefix(requestModel, "google/") {
						upstreamBody = rewriteModelField(upstreamBody, "google/"+requestModel)
					}
				case "deepseek", "deepseek-v3":
					if !strings.HasPrefix(requestModel, "deepseek-ai/") {
						upstreamBody = rewriteModelField(upstreamBody, "deepseek-ai/"+requestModel)
					}
				case "qwen":
					if !strings.HasPrefix(requestModel, "qwen/") {
						upstreamBody = rewriteModelField(upstreamBody, "qwen/"+requestModel)
					}
				case "zai":
					if !strings.HasPrefix(requestModel, "zai-org/") {
						upstreamBody = rewriteModelField(upstreamBody, "zai-org/"+requestModel)
					}
				case "meta":
					if !strings.HasPrefix(requestModel, "meta/") {
						upstreamBody = rewriteModelField(upstreamBody, "meta/"+requestModel)
					}
				case "xai":
					if !strings.HasPrefix(requestModel, "xai/") {
						upstreamBody = rewriteModelField(upstreamBody, "xai/"+requestModel)
					}
				}
			}

			// --- max_tokens clamping for providers with low limits ---
			// Llama 4 on Vertex AI caps output at 8192 tokens; many clients
			// send a much higher default (e.g. 32000) which causes 400 errors.
			if activeProvName == "meta" {
				upstreamBody = clampMaxTokens(upstreamBody, 8192)
			}

			// --- Path rewriting ---
			modelForPath := translatedModel
			if modelForPath == "" {
				modelForPath = requestModel
			}
			if modelForPath != "" && !isSafeModelName(modelForPath) {
				slog.Warn("blocked request: invalid model name (possible path traversal)",
					"model", modelForPath, "provider", activeProvName, "user_id", effectiveUserID)
				ProxyErrorResponse(w, http.StatusBadRequest, "invalid model name", "invalid_request_error")
				return
			}
			if attemptProvider.PathRewriter != nil && modelForPath != "" {
				if apr, ok := attemptProvider.PathRewriter.(ActionPathRewriter); ok {
					upstreamPath2 = apr.RewritePathForRequest(upstreamPath, modelForPath, isStreaming)
				} else {
					upstreamPath2 = attemptProvider.PathRewriter.RewritePath(modelForPath, isStreaming)
				}
			}

			// --- Stream usage injection ---
			if isStreaming && attemptProvider.FormatTranslator == nil {
				upstreamBody = injectStreamUsageOption(activeProvName, upstreamBody)
			}

			effectiveUpstreamURL, effectiveUpstreamPath, applyFlex := p.resolveFlexPayGoForAttempt(
				r, caller, attemptProvider, upstreamPath2, requestID,
			)
			activeProvider.UpstreamURL = effectiveUpstreamURL
			upstreamPath2 = effectiveUpstreamPath

			// Build the upstream request.
			upstreamURL := effectiveUpstreamURL + upstreamPath2
			managedAuth := attemptProvider.TokenSource != nil || attemptProvider.RequestSigner != nil
			if q := sanitizedQuery(r.URL.RawQuery, managedAuth); q != "" {
				upstreamURL += "?" + q
			}

			upstreamCtx, streamCancel := context.WithTimeout(context.WithoutCancel(r.Context()), upstreamRequestTimeout(isStreaming))
			upstreamReq, reqErr := http.NewRequestWithContext(upstreamCtx, r.Method, upstreamURL, bytes.NewReader(upstreamBody))
			if reqErr != nil {
				streamCancel()
				ProxyErrorResponse(w, http.StatusInternalServerError, "failed to create upstream request", "server_error")
				return
			}

			// Forward headers.
			forwardHeaders(r, upstreamReq, activeProvName, attemptProvider.TokenSource != nil || attemptProvider.RequestSigner != nil || attemptProvider.APIKey != "", p.passthroughHeaders...)
			if applyFlex {
				upstreamReq.Header.Set(flexPayGoRequestTypeHeader, flexPayGoSharedValue)
				upstreamReq.Header.Set(flexPayGoSharedRequestTypeHeader, flexPayGoFlexValue)
			}

			// Pre-generate span ID for traceparent.
			proxySpanID = GenerateSpanID()

			// Inject traceparent.
			upstreamReq.Header.Set("Traceparent",
				fmt.Sprintf("00-%s-%s-01", traceCtx.traceID, proxySpanID))

			// --- Auth injection ---
			if attemptProvider.RequestSigner != nil {
				if signErr := attemptProvider.RequestSigner.SignRequest(r.Context(), upstreamReq, upstreamBody); signErr != nil {
					streamCancel()
					slog.Error("failed to sign request", "provider", activeProvName, "error", signErr)
					// Auth errors on fallback: try next provider.
					if providerIdx < len(providerAttempts)-1 || attempt < maxAttempts {
						continue
					}
					ProxyErrorResponse(w, http.StatusInternalServerError, "failed to sign upstream request", "server_error")
					return
				}
			} else if attemptProvider.TokenSource != nil {
				token, tokenErr := attemptProvider.TokenSource.Token()
				if tokenErr != nil {
					streamCancel()
					slog.Error("failed to get auth token", "provider", activeProvName, "error", tokenErr)
					if providerIdx < len(providerAttempts)-1 || attempt < maxAttempts {
						continue
					}
					ProxyErrorResponse(w, http.StatusInternalServerError, "failed to obtain cloud credentials", "server_error")
					return
				}
				upstreamReq.Header.Set("Authorization", "Bearer "+token.AccessToken)
			} else if attemptProvider.APIKey != "" {
				if attemptProvider.AuthHeader != "" {
					upstreamReq.Header.Set(attemptProvider.AuthHeader, attemptProvider.APIKey)
				} else {
					upstreamReq.Header.Set("Authorization", "Bearer "+attemptProvider.APIKey)
				}
			}

			// Propagate request ID to upstream.
			upstreamReq.Header.Set("X-Request-ID", requestID)

			// Execute the upstream request.
			resp, lastErr = p.client.Do(upstreamReq)
			if lastErr != nil {
				streamCancel()
				slog.Error("upstream request failed", "provider", activeProvName, "error", lastErr,
					"attempt", attemptCount, "request_id", requestID)
				p.recordCircuitBreaker(activeProvName, true)

				if p.retryConfig.ShouldRetry(attempt, nil, lastErr, false) {
					continue
				}
				// Exhausted retries for this provider — try fallback.
				break
			}
			// Connection succeeded.
			// Do NOT cancel streamCancel here — the response body needs the
			// context alive for streaming. Transfer ownership to outer scope.
			winningStreamCancel = streamCancel

			ttfb = time.Since(startTime)

			// Record circuit breaker state.
			p.recordCircuitBreaker(activeProvName, resp.StatusCode >= 500)

			// Check if this response should trigger retry or fallback.
			// Fallback eligibility is decoupled from retryConfig.Enabled so
			// that fallback chains fire even when same-provider retry is off.
			isRetryableStatus := p.retryConfig.IsRetryableStatus(resp.StatusCode)
			hasFallbacks := len(providerAttempts) > 1
			isRetryableResp := (p.retryConfig.Enabled || hasFallbacks) && isRetryableStatus

			// Non-retryable status (200, 400, 401, etc.) — accept it immediately.
			if !isRetryableResp {
				goto done
			}

			// Retryable status but still have attempts left — retry this provider.
			if attempt < maxAttempts {
				slog.Info("retryable upstream error",
					"provider", activeProvName, "status", resp.StatusCode,
					"attempt", attemptCount, "request_id", requestID)
				streamCancel()
				winningStreamCancel = nil
				continue
			}

			// Retryable status but max attempts exhausted — break to try next fallback.
			// Do NOT cancel the response context here: if this is the last provider,
			// resp will be forwarded to the client and its context must stay alive.
			// The outer fallback branch (lines below) handles cancellation for
			// discarded intermediate responses only.
			slog.Info("retryable upstream error (attempts exhausted)",
				"provider", activeProvName, "status", resp.StatusCode,
				"attempt", attemptCount, "request_id", requestID)
			break
		}
		// Exhausted retries for this provider. If we got a response (even an error one),
		// and it's the last provider, use it. Otherwise try next fallback.
		if resp != nil && providerIdx < len(providerAttempts)-1 {
			_ = resp.Body.Close()
			resp = nil
			if winningStreamCancel != nil {
				winningStreamCancel()
				winningStreamCancel = nil
			}
		}
	}

done:
	// All attempts exhausted — return the last error to the client.
	if resp == nil {
		ProxyErrorResponse(w, http.StatusBadGateway, "upstream provider unavailable", "upstream_error")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	// Use the provider that actually succeeded (or was last attempted).
	provider = activeProvider
	providerName = activeProvName

	// Log retry outcome if we retried.
	if attemptCount > 1 {
		slog.Info("retry outcome",
			"final_provider", providerName, "final_status", resp.StatusCode,
			"total_attempts", attemptCount, "request_id", requestID)
	}

	// Return request ID to the client.
	w.Header().Set("X-Request-ID", requestID)

	// Check circuit breaker — if open, skip observability but still forward.
	cbAllow = p.breakers[providerName].AllowRequest()

	// CRIT-17: Skip observability for utility endpoints (e.g. count_tokens,
	// tokenize) that don't generate tokens. Parsing their response as a chat
	// completion produces misleading 0-token spans and incorrect billing.
	// The proxy still forwards transparently — only span/billing is suppressed.
	if isUtilityEndpoint(upstreamPath) {
		cbAllow = false
		slog.Debug("skipping observability for utility endpoint",
			"provider", providerName, "path", upstreamPath, "request_id", requestID)
	}

	// ── Resolve effective cache TTL for Anthropic cost normalization (#191) ──
	extendedTTL = false
	if ttlOverride != "" {
		extendedTTL = ParseCacheTTL(ttlOverride) == CacheTTL1h
	} else if ft, ok := provider.FormatTranslator.(*AnthropicFormatTranslator); ok {
		extendedTTL = ft.GetCacheTTL() == CacheTTL1h
	} else if provider.FormatTranslator == nil && isAnthropicProvider(providerName) {
		extendedTTL = extractAnthropicCacheTTL(reqBody)
	}

	// Transfer budget reservation ownership to the response handler.
	// Zero out so the deferred release guard (above) becomes a no-op.
	reserved := budgetReserved
	budgetReserved = 0
	taskRes := taskReserved
	taskReserved = 0

	// Safety net: release task reservation if handler returns without
	// clearing it (e.g. read failure, response-size error). The handler
	// sets *taskReserved=0 after successful deduction, making this a no-op
	// in the normal path.
	defer func() {
		if taskRes > 0 {
			p.taskPendingSpend.Release(jobID, taskRes)
		}
	}()

	if isStreaming && resp.StatusCode == http.StatusOK {
		p.handleStreamingResponse(w, r, resp, provider, reqBody, startTime, ttfb, requestID, sessionID, effectiveUserID, tenantID, jobID, cbAllow, traceCtx, proxySpanID, extendedTTL, &reserved, &taskRes)
	} else {
		p.handleStandardResponse(w, r, resp, provider, reqBody, startTime, ttfb, requestID, sessionID, effectiveUserID, tenantID, jobID, cbAllow, traceCtx, proxySpanID, extendedTTL, &reserved, &taskRes)
	}
}

// recordCircuitBreaker records success/failure for the provider's circuit breaker.
func (p *Proxy) recordCircuitBreaker(providerName string, failed bool) {
	cb, ok := p.breakers[providerName]
	if !ok {
		return
	}
	if failed {
		cb.RecordFailure()
		if cb.State() == CircuitOpen {
			slog.Warn("circuit breaker tripped",
				"provider", providerName,
				"state", cb.State().String())
		}
	} else {
		cb.RecordSuccess()
	}
}

func (p *Proxy) handleStandardResponse(
	w http.ResponseWriter, r *http.Request,
	resp *http.Response, provider Provider,
	reqBody []byte, startTime time.Time,
	ttfb time.Duration,
	requestID string,
	sessionID string,
	effectiveUserID string,
	tenantID string,
	jobID string,
	cbAllow bool,
	traceCtx *traceContext,
	proxySpanID string,
	extendedTTL bool, // true = Anthropic 1h TTL (2.0× cache creation rate)
	budgetReserved *float64, // pending-spend reservation to release after DeductSpend
	taskReserved *float64, // task-level pending-spend reservation (#779)
) {
	// Read the full response (reject if over 10MB to prevent OOM under concurrent load).
	// CRIT-15: Previously 50MB — with 100 concurrent requests that's 5GB of heap.
	// Matches the 10MB request body limit for symmetry.
	const respLimit = int64(10 << 20)
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, respLimit+1))
	if err != nil {
		ProxyErrorResponse(w, http.StatusBadGateway, "failed to read upstream response", "upstream_error")
		return
	}
	if int64(len(respBody)) > respLimit {
		ProxyErrorResponse(w, http.StatusBadGateway, "upstream response too large", "upstream_error")
		return
	}

	endTime := time.Now()

	// Gemini thought_signature capture for gemini-oai (store for next turn injection)
	if p.thoughtSigs != nil && resp.StatusCode == http.StatusOK && (provider.Name == "gemini-oai" || provider.Name == "google" || provider.Name == "gemini-vertex") {
		p.thoughtSigs.ExtractAndStoreFromResponse(respBody, provider.Name)
	}

	// --- Response translation ---
	// Translate response back to client format if provider has a FormatTranslator.
	clientBody := respBody
	var translationFailed bool
	if provider.FormatTranslator != nil && resp.StatusCode == http.StatusOK {
		model, _ := extractRequestInfo(provider.Name, reqBody)
		translated, transErr := provider.FormatTranslator.TranslateResponse(respBody, model)
		if transErr != nil {
			rawLen := len(respBody)
			var rawPreview string
			if rawLen > 256 {
				rawPreview = string(respBody[:256]) + "... [truncated]"
			} else {
				rawPreview = string(respBody)
			}
			slog.Error("response translation failed",
				"provider", provider.Name,
				"model", model,
				"error", transErr,
				"raw_len", rawLen,
				"raw_preview", rawPreview,
			)
			translationFailed = true
			errBytes, _ := json.Marshal(openAIErrorResponse{
				Error: openAIErrorDetail{
					Message: fmt.Sprintf("failed to translate upstream response: %v", transErr),
					Type:    "bad_gateway",
					Code:    "502",
				},
			})
			clientBody = errBytes
		} else {
			clientBody = translated
		}
	}

	// Forward only allowlisted response headers to prevent leaking upstream
	// provider internals (rate limit metadata, server versions, Set-Cookie, etc.).
	// See security audit HIGH-5 / #599.
	for k, vv := range resp.Header {
		if !isAllowedResponseHeader(k) {
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	statusCode := resp.StatusCode
	if translationFailed {
		statusCode = http.StatusBadGateway
		w.Header().Del("Content-Encoding")
		w.Header().Set("Content-Type", "application/json")
	}
	// Fix content-length if we translated or errored on translation.
	if provider.FormatTranslator != nil && resp.StatusCode == http.StatusOK {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(clientBody)))
	}
	w.WriteHeader(statusCode)
	_, _ = w.Write(clientBody)

	// ── Budget deduction (SYNCHRONOUS) ──
	// Deduct BEFORE returning from the handler so the next request's
	// CheckBudget sees the updated spend. This adds ~30ms (one Firestore
	// transaction) AFTER the response is fully written — zero user-visible
	// latency. Previously this ran inside the async span goroutine, causing
	// CheckBudget to read stale spend data and allowing sequential calls to
	// overshoot the budget (e.g. $9.45 spent on a $5 limit).
	//
	// SECURITY: Budget deduction is decoupled from cbAllow. Even when the
	// circuit breaker is open, we must still deduct spend and release the
	// pending-spend reservation. Otherwise users get free LLM usage during
	// CB open windows, and leaked reservations progressively block users.
	if p.users != nil && effectiveUserID != "" {
		model, _ := extractRequestInfo(provider.Name, reqBody)
		_, inputTokens, outputTokens := extractResponseInfo(provider.Name, respBody)
		// Normalize cached input tokens for accurate budget deduction.
		// All parsers return raw counts; the calculator applies provider-
		// and model-specific cache discounts (e.g. Anthropic 90% read,
		// Google 90% for 2.5+, OpenAI 50%).
		ct := extractCacheTokens(provider.Name, respBody)
		if model == "" {
			model = extractModelFromResponse(provider.Name, respBody)
		}
		inputTokens = p.calc.NormalizeCachedInputWithTTL(provider.Name, model, inputTokens, ct.CacheReadTokens, ct.CacheCreationTokens, extendedTTL)
		deductCtx, deductCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
		p.deductBudget(deductCtx, provider, model, effectiveUserID, jobID, inputTokens, outputTokens, time.Since(startTime))
		deductCancel()
		// Clear the pending-spend reservation now that DeductSpend has
		// recorded the actual cost in Firestore. The deferred Release in
		// ServeHTTP will see 0 and become a no-op.
		if budgetReserved != nil && *budgetReserved > 0 {
			p.pendingSpend.Release(effectiveUserID, *budgetReserved)
			*budgetReserved = 0
		}
		if taskReserved != nil && *taskReserved > 0 {
			p.taskPendingSpend.Release(jobID, *taskReserved)
			*taskReserved = 0
		}
	} else if p.spendTracker != nil {
		// Solo mode: no UserStore but spend tracker is active.
		// Record per-model spend so daily limits work without Firestore.
		model, _ := extractRequestInfo(provider.Name, reqBody)
		_, inputTokens, outputTokens := extractResponseInfo(provider.Name, respBody)
		ct := extractCacheTokens(provider.Name, respBody)
		if model == "" {
			model = extractModelFromResponse(provider.Name, respBody)
		}
		inputTokens = p.calc.NormalizeCachedInputWithTTL(provider.Name, model, inputTokens, ct.CacheReadTokens, ct.CacheCreationTokens, extendedTTL)
		cost := p.calc.Calculate(pricingProvider(provider.Name), model, inputTokens, outputTokens)
		limitUser := effectiveUserID
		if limitUser == "" {
			limitUser = "local"
		}
		p.spendTracker.Record(limitUser, model, cost, p.effectiveLimits(r.Context(), limitUser))
	}

	// Create observability span (async — don't block the handler).
	// CRIT-16: Use bounded semaphore to prevent goroutine accumulation
	// under Firestore contention (previously unbounded).
	if cbAllow {
		spanCtx, spanCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		select {
		case p.spanSem <- struct{}{}:
			safeGo(func() {
				defer func() { <-p.spanSem }()
				defer spanCancel()
				p.createSpan(spanCtx, provider, reqBody, respBody, startTime, endTime, resp.StatusCode, ttfb, requestID, sessionID, effectiveUserID, tenantID, jobID, traceCtx, proxySpanID, extendedTTL)
			})
		default:
			spanCancel()
			p.droppedSpans.Add(1)
			if p.metrics != nil {
				p.metrics.DroppedSpans.Add(context.Background(), 1)
			}
			slog.Warn("span dropped: too many pending", "provider", provider.Name, "request_id", requestID)
		}
	} else {
		slog.Debug("skipping span creation (circuit open)", "provider", provider.Name, "request_id", requestID)
	}
}

func (p *Proxy) handleStreamingResponse(
	w http.ResponseWriter, r *http.Request,
	resp *http.Response, provider Provider,
	reqBody []byte, startTime time.Time,
	ttfb time.Duration,
	requestID string,
	sessionID string,
	effectiveUserID string,
	tenantID string,
	jobID string,
	cbAllow bool,
	traceCtx *traceContext,
	proxySpanID string,
	extendedTTL bool, // true = Anthropic 1h TTL (2.0× cache creation rate)
	budgetReserved *float64, // pending-spend reservation to release after DeductSpend
	taskReserved *float64, // task-level pending-spend reservation (#779)
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		ProxyErrorResponse(w, http.StatusInternalServerError, "streaming not supported", "server_error")
		return
	}

	// Forward only allowlisted response headers for SSE.
	// See security audit HIGH-5 / #599.
	for k, vv := range resp.Header {
		if !isAllowedResponseHeader(k) {
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	// Determine model name for stream chunk translation and token accounting.
	var streamState StreamState
	streamModel, _ := extractRequestInfo(provider.Name, reqBody)
	if streamModel == "" {
		streamModel = extractModelFromURLPath(r.URL.Path)
	}

	// Tee the stream: forward to client AND buffer for observability.
	// The buffer captures the full SSE payload so trace content in BigQuery
	// is never truncated and the usage chunk (at stream-end) is always
	// present for accurate token/cost attribution.
	//
	// Cap at 10MB (matching the standard response respLimit) to prevent
	// unbounded memory growth under concurrent load. 10MB comfortably fits
	// any realistic LLM streaming response; if exceeded, content is
	// truncated but the stream still forwards to the client uninterrupted.
	var streamBuffer bytes.Buffer
	const maxStreamCapture = 10 << 20 // 10MB — matches respLimit
	const maxTailCapture = 128 << 10  // 128KB — comfortably fits final usage and message_delta chunks (#525)
	tailBuffer := newRollingBuffer(maxTailCapture)
	streamCapped := false
	buf := make([]byte, 4096)
	var ttft time.Duration
	isFirstChunk := true
	streamCompleted := false // tracks whether stream ended normally
	var totalBytesStreamed int64

	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if isFirstChunk {
				ttft = time.Since(startTime)
				isFirstChunk = false
			}

			chunk := buf[:n]
			totalBytesStreamed += int64(n)

			// Buffer raw upstream data for observability (before translation).
			if cbAllow && !streamCapped {
				if streamBuffer.Len()+n > maxStreamCapture {
					streamCapped = true
					remainingSpace := maxStreamCapture - streamBuffer.Len()
					if remainingSpace > 0 {
						streamBuffer.Write(chunk[:remainingSpace])
					}
					slog.Warn("stream capture truncated at 10MB",
						"provider", provider.Name, "request_id", requestID)
				} else {
					streamBuffer.Write(chunk)
				}
			}
			// Always maintain rolling tail buffer so final usage chunks and
			// token accounting are never lost regardless of response size or
			// circuit breaker state (#525).
			_, _ = tailBuffer.Write(chunk)

			// Translate chunk if provider has a FormatTranslator.
			if provider.FormatTranslator != nil {
				translated, transErr := provider.FormatTranslator.TranslateStreamChunk(chunk, streamModel, &streamState)
				if transErr != nil {
					slog.Debug("stream chunk translation failed", "error", transErr)
					// Forward raw chunk on error.
					_, _ = w.Write(chunk)
				} else {
					_, _ = w.Write(translated)
				}
			} else {
				_, _ = w.Write(chunk)
			}
			flusher.Flush()
		}
		if err != nil {
			if err == io.EOF {
				streamCompleted = true
			}
			break
		}
	}

	endTime := time.Now()

	// Gemini thought_signature capture for streaming (gemini-oai)
	if p.thoughtSigs != nil && (provider.Name == "gemini-oai" || provider.Name == "google" || provider.Name == "gemini-vertex") {
		p.thoughtSigs.ExtractAndStoreFromStream(streamBuffer.Bytes(), provider.Name)
	}

	// Reconcile stream info across head buffer and tail buffer (#525).
	streamInfo := p.extractStreamInfo(
		provider,
		streamModel,
		reqBody,
		streamBuffer.Bytes(),
		tailBuffer.Bytes(),
		streamCapped,
		streamCompleted,
		totalBytesStreamed,
		requestID,
	)

	// ── Budget deduction (SYNCHRONOUS) — same rationale as handleStandardResponse.
	if p.users != nil && effectiveUserID != "" {
		model := streamInfo.model
		if model == "" {
			model, _ = extractRequestInfo(provider.Name, reqBody)
		}
		inputTokens := streamInfo.inputTokens
		outputTokens := streamInfo.outputTokens
		ct := streamInfo.cacheTokens
		inputTokens = p.calc.NormalizeCachedInputWithTTL(provider.Name, model, inputTokens, ct.CacheReadTokens, ct.CacheCreationTokens, extendedTTL)
		deductCtx, deductCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
		p.deductBudget(deductCtx, provider, model, effectiveUserID, jobID, inputTokens, outputTokens, time.Since(startTime))
		deductCancel()
		if budgetReserved != nil && *budgetReserved > 0 {
			p.pendingSpend.Release(effectiveUserID, *budgetReserved)
			*budgetReserved = 0
		}
		if taskReserved != nil && *taskReserved > 0 {
			p.taskPendingSpend.Release(jobID, *taskReserved)
			*taskReserved = 0
		}
	} else if p.spendTracker != nil {
		// Solo mode: record per-model spend for daily limits.
		model := streamInfo.model
		if model == "" {
			model, _ = extractRequestInfo(provider.Name, reqBody)
		}
		inputTokens := streamInfo.inputTokens
		outputTokens := streamInfo.outputTokens
		ct := streamInfo.cacheTokens
		inputTokens = p.calc.NormalizeCachedInputWithTTL(provider.Name, model, inputTokens, ct.CacheReadTokens, ct.CacheCreationTokens, extendedTTL)
		cost := p.calc.Calculate(pricingProvider(provider.Name), model, inputTokens, outputTokens)
		limitUser := effectiveUserID
		if limitUser == "" {
			limitUser = "local"
		}
		p.spendTracker.Record(limitUser, model, cost, p.effectiveLimits(r.Context(), limitUser))
	}

	// Create observability span (async — don't block the handler).
	// CRIT-16: Use bounded semaphore to prevent goroutine accumulation.
	if cbAllow {
		spanCtx, spanCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		select {
		case p.spanSem <- struct{}{}:
			safeGo(func() {
				defer func() { <-p.spanSem }()
				defer spanCancel()
				p.createStreamingSpan(spanCtx, provider, reqBody, streamInfo, streamCapped, totalBytesStreamed, startTime, endTime, ttfb, ttft, requestID, sessionID, effectiveUserID, tenantID, jobID, traceCtx, proxySpanID, extendedTTL)
			})
		default:
			spanCancel()
			p.droppedSpans.Add(1)
			if p.metrics != nil {
				p.metrics.DroppedSpans.Add(context.Background(), 1)
			}
			slog.Warn("streaming span dropped: too many pending", "provider", provider.Name, "request_id", requestID)
		}
	} else {
		slog.Debug("skipping streaming span (circuit open)", "provider", provider.Name, "request_id", requestID)
	}
}

// spanParams holds the parsed data needed to build an observability span.
// Both standard and streaming responses produce the same struct; the only
// difference is how they parse the upstream response.
type spanParams struct {
	provider         Provider
	model            string
	sessionID        string
	effectiveUserID  string // resolved end-user identity (auth email > auth UID)
	tenantID         string // downstream customer/tenant (from Baggage or header)
	jobID            string // experiment/job ID (from Baggage or header)
	inputContent     string
	outputContent    string
	reasoningContent string
	inputTokens      int64
	outputTokens     int64
	thinkingTokens   int64
	promptTokens     int64       // true prompt size, cache tokens included
	cacheCostUSD     float64     // USD charged for the cache tokens
	cacheTokens      CacheTokens // raw prompt cache breakdown
	startTime        time.Time
	endTime          time.Time
	status           storage.SpanStatus
	ttfb             time.Duration
	requestID        string
	extraAttrs       map[string]string // streaming-specific, status code, etc.
	namePrefix       string            // e.g. "openai.chat" or "openai.chat.stream"
	traceCtx         *traceContext     // W3C trace context from caller (nil = generate new)
	proxySpanID      string            // pre-generated span ID (for outgoing traceparent)
}

// deductBudget handles the synchronous budget deduction after a response is
// written. This MUST run in the request handler goroutine (not async) so that
// the next request's CheckBudget reads the updated spend from Firestore.
// Extracted from buildSpan to decouple billing timing from span creation.
func (p *Proxy) deductBudget(ctx context.Context, provider Provider, model, userID, jobID string, inputTokens, outputTokens int64, duration time.Duration) {
	if p.users == nil || userID == "" {
		return
	}

	isSA := isServiceAccountID(userID)

	if inputTokens < 0 {
		inputTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	totalTokens := inputTokens + outputTokens
	cost := p.calc.Calculate(pricingProvider(provider.Name), model, inputTokens, outputTokens)
	// Time-based cost fallback for self-hosted models.
	if cost == 0 {
		cost = p.calc.CalculateTimeBased(pricingProvider(provider.Name), model, duration)
	}

	// #736: SA-specific spend logging for observability (in addition to
	// the normal DeductSpend path that SAs now share with human users).
	if isSA && (cost > 0 || totalTokens > 0) {
		p.saSpendMicroUSD.Add(int64(math.Round(cost * 1_000_000)))
		slog.Info("sa_spend: service account usage",
			"sa_id", userID,
			"provider", provider.Name,
			"model", model,
			"cost_usd", cost,
			"input_tokens", inputTokens,
			"output_tokens", outputTokens,
			"total_tokens", totalTokens,
		)
	}

	// #278: Record per-model daily spend in the in-memory tracker.
	// This must happen even if DeductSpend fails, since the upstream
	// response was already forwarded (spend happened, we're tracking it).
	if p.spendTracker != nil && cost > 0 {
		p.spendTracker.Record(userID, model, cost, p.effectiveLimits(ctx, userID))
	}

	// #10: DeductSpend is called when CostUSD>0 OR TotalTokens>0.
	// The TotalTokens>0 case handles: unknown cloud models (cost=$0 from pricing
	// gap), streaming calls where the buffer cap lost the usage chunk, and any
	// other zero-cost path. We still want AllTokensUsed incremented for them.
	if cost <= 0 && totalTokens <= 0 {
		return
	}

	// CRIT-13: retry DeductSpend up to 3 times with exponential backoff.
	const maxDeductAttempts = 3
	var deductErr error
	for attempt := 0; attempt < maxDeductAttempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt*attempt) * 200 * time.Millisecond
			slog.Warn("deduct_spend: retrying after failure",
				"user_id", userID,
				"attempt", attempt+1,
				"backoff_ms", backoff.Milliseconds(),
				"error", deductErr)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		}
		deductErr = p.users.DeductSpend(ctx, userID, cost, totalTokens)
		if deductErr == nil {
			break
		}
	}
	if deductErr != nil {
		// CRIT-3: Queue to durable outbox instead of silently dropping.
		if p.spendOutbox != nil {
			if qErr := p.spendOutbox.Enqueue(ctx, spendoutbox.SpendRecord{
				UserID:  userID,
				TaskID:  jobID,
				CostUSD: cost,
				Tokens:  totalTokens,
			}); qErr != nil {
				slog.Error("deduct_spend: CRITICAL — failed to enqueue to outbox",
					"user_id", userID, "cost_usd", cost, "tokens", totalTokens,
					"enqueue_error", qErr, "original_error", deductErr)
			} else {
				slog.Warn("deduct_spend: queued to outbox for retry",
					"user_id", userID, "cost_usd", cost, "tokens", totalTokens,
					"attempts", maxDeductAttempts, "error", deductErr)
			}
		} else {
			slog.Error("deduct_spend: all retries exhausted — spend not recorded (no outbox)",
				"user_id", userID, "cost_usd", cost, "tokens", totalTokens,
				"attempts", maxDeductAttempts, "error", deductErr)
		}
		return
	}

	// #779: Task budget deduction (separate Firestore document group).
	// On failure, enqueue to outbox so the worker retries DeductTaskSpend.
	if jobID != "" && cost > 0 {
		if taskErr := p.users.DeductTaskSpend(ctx, jobID, cost); taskErr != nil {
			slog.Warn("task_deduct_spend: failed, enqueueing to outbox",
				"job_id", jobID, "cost_usd", cost, "error", taskErr)
			if p.spendOutbox != nil {
				// Enqueue a task-only record (UserID already deducted above).
				// The worker calls DeductTaskSpend when TaskID is set.
				if qErr := p.spendOutbox.Enqueue(ctx, spendoutbox.SpendRecord{
					UserID:  userID,
					TaskID:  jobID,
					CostUSD: cost,
					Tokens:  0, // user spend already recorded; task-only retry
				}); qErr != nil {
					slog.Error("task_deduct_spend: CRITICAL — failed to enqueue to outbox",
						"job_id", jobID, "cost_usd", cost,
						"enqueue_error", qErr, "original_error", taskErr)
				}
			}
		}
	}

	// Best-effort: update the user's last-active timestamp (proxy usage).
	select {
	case p.asyncSem <- struct{}{}:
		safeGo(func() {
			defer func() { <-p.asyncSem }()
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := p.users.TouchLastActive(bgCtx, userID); err != nil {
				slog.Warn("touch_last_active failed", "user_id", userID, "error", err)
			}
		})
	default:
		p.droppedAsync.Add(1)
		if p.metrics != nil {
			p.metrics.DroppedAsync.Add(context.Background(), 1)
		}
		slog.Debug("async op dropped: too many pending", "op", "touch_last_active", "user_id", userID)
	}

	// Async: threshold notification is best-effort.
	if p.budgetCk != nil {
		select {
		case p.asyncSem <- struct{}{}:
			safeGo(func() {
				defer func() { <-p.asyncSem }()
				bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				budget, err := p.users.GetBudget(bgCtx, userID)
				if err == nil && budget != nil && budget.LimitUSD > 0 {
					var email string
					user, uerr := p.users.GetUser(bgCtx, userID)
					if uerr == nil && user != nil {
						email = user.Email
					}
					p.budgetCk.CheckAndNotify(bgCtx, userID, email, budget.PeriodKey,
						notify.DeductResult{
							SpentUSD: budget.SpentUSD,
							LimitUSD: budget.LimitUSD,
						})
				}
			})
		default:
			p.droppedAsync.Add(1)
			if p.metrics != nil {
				p.metrics.DroppedAsync.Add(context.Background(), 1)
			}
			slog.Debug("async op dropped: too many pending", "op", "budget_notify", "user_id", userID)
		}
	}
}

// promptTokensFor returns the true prompt size of a request. OpenAI and Google
// report prompt tokens inclusive of cache, so the raw input already covers it.
// Additive providers such as Anthropic report fresh input only, so the cache
// counts are added back. The cost-normalized input is not usable here because
// it has the cache discounts baked in.
func promptTokensFor(calc *costcalc.Calculator, provider string, rawInput int64, ct CacheTokens) int64 {
	if cfg, ok := calc.GetCacheDiscount(pricingProvider(provider)); ok && !cfg.InputIncludesCache {
		return rawInput + ct.CacheReadTokens + ct.CacheCreationTokens
	}
	return rawInput
}

// buildSpan constructs a storage.Span from parsed parameters and submits it.
// Budget deduction is handled separately by deductBudget (called synchronously
// in the request handler) — buildSpan only handles span creation and storage.
func (p *Proxy) buildSpan(ctx context.Context, params spanParams) {
	totalTokens := params.inputTokens + params.outputTokens
	pprov := pricingProvider(params.provider.Name)
	cost := p.calc.Calculate(pprov, params.model, params.inputTokens, params.outputTokens)

	// Time-based cost fallback for self-hosted models (e.g. Cloud Run GPU).
	// When per-token cost is $0 but the model has per_second_usd pricing,
	// compute cost from request duration instead.
	if cost == 0 {
		duration := params.endTime.Sub(params.startTime)
		cost = p.calc.CalculateTimeBased(pprov, params.model, duration)
	}

	// Snapshot point-in-time pricing so historical spans retain the rates
	// that were active at request time (enables cost auditing, #321).
	// Use ResolveEffective to capture the tier-adjusted rates that were
	// actually used for cost calculation (e.g. Gemini 2.5 Pro >200K tokens).
	var inputRate, outputRate, discountPct, globalDisc float64
	if pricing, ok := p.calc.ResolveEffective(pprov, params.model, params.inputTokens); ok {
		inputRate = pricing.InputPerMillion
		outputRate = pricing.OutputPerMillion
		discountPct = pricing.DiscountPercent
	}
	globalDisc = p.calc.GlobalDiscount()

	attrs := map[string]string{
		"proxy.upstream":  params.provider.UpstreamURL,
		"http.ttfb_ms":    fmt.Sprintf("%d", params.ttfb.Milliseconds()),
		"http.request_id": params.requestID,
	}
	for k, v := range params.extraAttrs {
		attrs[k] = v
	}
	// Expose raw cache token counts as attributes so the UI can show
	// cache utilization regardless of provider (Anthropic, OpenAI, Google).
	if params.cacheTokens.CacheReadTokens > 0 {
		attrs["gen_ai.usage.cache_read_tokens"] = fmt.Sprintf("%d", params.cacheTokens.CacheReadTokens)
	}
	if params.cacheTokens.CacheCreationTokens > 0 {
		attrs["gen_ai.usage.cache_creation_tokens"] = fmt.Sprintf("%d", params.cacheTokens.CacheCreationTokens)
	}
	if params.promptTokens > 0 {
		attrs["gen_ai.usage.prompt_tokens"] = fmt.Sprintf("%d", params.promptTokens)
	}
	if params.cacheCostUSD > 0 {
		attrs["gen_ai.usage.cache_cost_usd"] = strconv.FormatFloat(params.cacheCostUSD, 'g', -1, 64)
	}
	if params.thinkingTokens > 0 {
		attrs["gen_ai.usage.thinking_tokens"] = fmt.Sprintf("%d", params.thinkingTokens)
	}

	// Use caller's trace context if present (W3C Trace Context propagation).
	// This nests the proxy span under the caller's OTel span.
	traceID := GenerateTraceID()
	parentSpanID := ""
	if params.traceCtx != nil {
		traceID = params.traceCtx.traceID
		parentSpanID = params.traceCtx.parentSpanID
	}

	span := storage.Span{
		SpanID:       params.proxySpanID,
		TraceID:      traceID,
		ParentSpanID: parentSpanID,
		Name:         params.namePrefix,
		Kind:         storage.SpanKindLLM,
		Status:       params.status,
		StartTime:    params.startTime,
		EndTime:      params.endTime,
		Duration:     params.endTime.Sub(params.startTime),
		ProjectID:    p.projectID,
		GenAI: &storage.GenAIAttributes{
			Model:               params.model,
			Provider:            params.provider.Name,
			InputTokens:         params.inputTokens,
			OutputTokens:        params.outputTokens,
			TotalTokens:         totalTokens,
			CostUSD:             cost,
			PromptTokens:        params.promptTokens,
			InputContent:        p.sanitizeSpanContent(params.inputContent),
			OutputContent:       p.sanitizeSpanContent(params.outputContent),
			ReasoningContent:    p.sanitizeSpanContent(params.reasoningContent),
			CacheReadTokens:     params.cacheTokens.CacheReadTokens,
			CacheCreationTokens: params.cacheTokens.CacheCreationTokens,
			ThinkingTokens:      params.thinkingTokens,
			CacheCostUSD:        params.cacheCostUSD,
			InputRate:           inputRate,
			OutputRate:          outputRate,
			DiscountPercent:     discountPct,
			GlobalDiscount:      globalDisc,
		},
		Attributes: attrs,
	}

	// Set user ID for per-user attribution (resolved once in handleProxy).
	span.UserID = params.effectiveUserID

	// Set session ID for conversation grouping.
	span.SessionID = params.sessionID

	// Set tenant ID for multitenant cost attribution.
	span.TenantID = params.tenantID

	// Set job ID for experiment/job-level cost attribution.
	span.JobID = params.jobID

	if p.submitter != nil {
		p.submitter.SubmitBatch([]storage.Span{span})
	}
	if p.metrics != nil {
		attrs := metric.WithAttributes(
			attribute.String("provider", params.provider.Name),
			attribute.String("model", params.model),
		)
		truePromptTokens := params.promptTokens
		if truePromptTokens <= 0 {
			truePromptTokens = params.inputTokens + params.cacheTokens.CacheReadTokens + params.cacheTokens.CacheCreationTokens
		}
		rawTotalTokens := truePromptTokens + params.outputTokens
		if rawTotalTokens > 0 {
			p.metrics.TokensProcessed.Add(context.Background(), rawTotalTokens, attrs)
		}
		if truePromptTokens > 0 {
			p.metrics.PromptTokens.Add(context.Background(), truePromptTokens, attrs)
		}
		if params.cacheTokens.CacheReadTokens > 0 {
			p.metrics.CacheReadTokens.Add(context.Background(), params.cacheTokens.CacheReadTokens, attrs)
		}
		if cost > 0 {
			p.metrics.CostUSD.Add(context.Background(), cost, attrs)
		}
	}

	slog.Info("proxy request completed",
		"provider", params.provider.Name,
		"model", params.model,
		"prompt_tokens", params.promptTokens,
		"cache_read_tokens", params.cacheTokens.CacheReadTokens,
		"cache_creation_tokens", params.cacheTokens.CacheCreationTokens,
		"output_tokens", params.outputTokens,
		"tokens", totalTokens,
		"cost_usd", cost,
		"latency", params.endTime.Sub(params.startTime),
		"request_id", params.requestID,
		"streaming", params.extraAttrs["proxy.streaming"] == "true",
	)
}

func (p *Proxy) createSpan(
	ctx context.Context, provider Provider,
	reqBody, respBody []byte,
	startTime, endTime time.Time,
	statusCode int,
	ttfb time.Duration,
	requestID string,
	sessionID string,
	effectiveUserID string,
	tenantID string,
	jobID string,
	traceCtx *traceContext,
	proxySpanID string,
	extendedTTL bool,
) {
	model, inputContent := extractRequestInfo(provider.Name, reqBody)
	outputContent, inputTokens, outputTokens := extractResponseInfo(provider.Name, respBody)
	thinkingTokens := extractThinkingTokens(provider.Name, respBody)
	ct := extractCacheTokens(provider.Name, respBody)
	rawInputTokens := inputTokens

	// For Google native, model is in the URL path, not the body.
	// Fall back to the response's modelVersion field.
	if model == "" {
		model = extractModelFromResponse(provider.Name, respBody)
	}

	// Extract <think> tags from output content (#312).
	// Only for known reasoning models — prevents corrupting legitimate
	// <think> content in non-reasoning model output (e.g. code examples).
	var reasoningContent string
	if isReasoningModel(model) {
		outputContent, reasoningContent = extractThinking(outputContent)
	}

	// Normalize cached input tokens via the calculator (handles all providers).
	// extendedTTL applies 2.0× for Anthropic 1-hour cache creation (#191).
	inputTokens = p.calc.NormalizeCachedInputWithTTL(provider.Name, model, inputTokens, ct.CacheReadTokens, ct.CacheCreationTokens, extendedTTL)
	promptTokens := promptTokensFor(p.calc, provider.Name, rawInputTokens, ct)
	cacheCostUSD := p.calc.CacheCostUSD(provider.Name, model, rawInputTokens, ct.CacheReadTokens, ct.CacheCreationTokens, extendedTTL)

	status := storage.SpanStatusOK
	if statusCode >= 400 {
		status = storage.SpanStatusError
	}

	p.buildSpan(ctx, spanParams{
		provider:         provider,
		model:            model,
		effectiveUserID:  effectiveUserID,
		tenantID:         tenantID,
		jobID:            jobID,
		inputContent:     inputContent,
		outputContent:    outputContent,
		reasoningContent: reasoningContent,
		inputTokens:      inputTokens,
		outputTokens:     outputTokens,
		thinkingTokens:   thinkingTokens,
		promptTokens:     promptTokens,
		cacheCostUSD:     cacheCostUSD,
		cacheTokens:      ct,
		startTime:        startTime,
		endTime:          endTime,
		status:           status,
		ttfb:             ttfb,
		requestID:        requestID,
		sessionID:        sessionID,
		namePrefix:       fmt.Sprintf("%s.chat", provider.Name),
		traceCtx:         traceCtx,
		proxySpanID:      proxySpanID,
		extraAttrs: map[string]string{
			"http.status": fmt.Sprintf("%d", statusCode),
		},
	})
}

func (p *Proxy) createStreamingSpan(
	ctx context.Context, provider Provider,
	reqBody []byte,
	streamInfo streamParseResult,
	streamCapped bool,
	totalBytesStreamed int64,
	startTime, endTime time.Time,
	ttfb time.Duration,
	ttft time.Duration,
	requestID string,
	sessionID string,
	effectiveUserID string,
	tenantID string,
	jobID string,
	traceCtx *traceContext,
	proxySpanID string,
	extendedTTL bool,
) {
	model, inputContent := extractRequestInfo(provider.Name, reqBody)
	if model == "" {
		model = streamInfo.model
	}
	outputContent := streamInfo.content
	inputTokens := streamInfo.inputTokens
	outputTokens := streamInfo.outputTokens
	thinkingTokens := streamInfo.thinkingTokens
	ct := streamInfo.cacheTokens
	rawInputTokens := inputTokens

	// Extract <think> tags from streaming output content (#312).
	// Only for known reasoning models — prevents corrupting legitimate
	// <think> content in non-reasoning model output (e.g. code examples).
	var reasoningContent string
	if isReasoningModel(model) {
		outputContent, reasoningContent = extractThinking(outputContent)
	}

	// Normalize cached input tokens via the calculator (handles all providers).
	// extendedTTL applies 2.0× for Anthropic 1-hour cache creation (#191).
	inputTokens = p.calc.NormalizeCachedInputWithTTL(provider.Name, model, inputTokens, ct.CacheReadTokens, ct.CacheCreationTokens, extendedTTL)
	promptTokens := promptTokensFor(p.calc, provider.Name, rawInputTokens, ct)
	cacheCostUSD := p.calc.CacheCostUSD(provider.Name, model, rawInputTokens, ct.CacheReadTokens, ct.CacheCreationTokens, extendedTTL)

	extraAttrs := map[string]string{
		"proxy.streaming": "true",
		"llm.ttft_ms":     fmt.Sprintf("%d", ttft.Milliseconds()),
	}
	if streamCapped {
		extraAttrs["proxy.stream_truncated"] = "true"
	}
	if streamInfo.streamStatus != storage.SpanStatusOK {
		extraAttrs["proxy.stream_incomplete"] = "true"
	}
	if streamInfo.isEstimated {
		extraAttrs["proxy.usage_estimated"] = "true"
	}
	if totalBytesStreamed > 0 {
		extraAttrs["proxy.total_bytes_streamed"] = fmt.Sprintf("%d", totalBytesStreamed)
	}

	p.buildSpan(ctx, spanParams{
		provider:         provider,
		model:            model,
		effectiveUserID:  effectiveUserID,
		tenantID:         tenantID,
		jobID:            jobID,
		inputContent:     inputContent,
		outputContent:    outputContent,
		reasoningContent: reasoningContent,
		inputTokens:      inputTokens,
		outputTokens:     outputTokens,
		thinkingTokens:   thinkingTokens,
		promptTokens:     promptTokens,
		cacheCostUSD:     cacheCostUSD,
		cacheTokens:      ct,
		startTime:        startTime,
		endTime:          endTime,
		status:           streamInfo.streamStatus,
		ttfb:             ttfb,
		requestID:        requestID,
		sessionID:        sessionID,
		namePrefix:       fmt.Sprintf("%s.chat.stream", provider.Name),
		traceCtx:         traceCtx,
		proxySpanID:      proxySpanID,
		extraAttrs:       extraAttrs,
	})
}

// --- Response header allowlist (#599) ---

// allowedResponseHeaders is the set of upstream response headers that are safe
// to forward to the client. All others are stripped to prevent leaking provider
// internals (rate-limit metadata, server versions, Set-Cookie, request IDs).
var allowedResponseHeaders = map[string]bool{
	"Content-Type":                     true,
	"Content-Length":                   true,
	"Content-Encoding":                 true,
	"Cache-Control":                    true,
	"Retry-After":                      true,
	"Vary":                             true,
	"Date":                             true,
	"Transfer-Encoding":                true,
	"Connection":                       true,
	"Access-Control-Allow-Origin":      true,
	"Access-Control-Expose-Headers":    true,
	"Access-Control-Allow-Credentials": true,
	// OpenAI-specific usage headers that clients rely on.
	"Openai-Organization":  true,
	"Openai-Processing-Ms": true,
	"X-Request-Id":         true,
}

// isAllowedResponseHeader reports whether the given header name is safe to
// forward from an upstream LLM provider response to the client.
func isAllowedResponseHeader(name string) bool {
	return allowedResponseHeaders[http.CanonicalHeaderKey(name)]
}

// MaxRequestBodyBytes returns the configured incoming request body cap in bytes.
func (p *Proxy) MaxRequestBodyBytes() int64 {
	return p.maxRequestBodyBytes
}

// --- Header forwarding ---

var blockedPassthroughHeaders = map[string]bool{
	"Authorization":                       true,
	"Proxy-Authorization":                 true,
	"Cookie":                              true,
	"Set-Cookie":                          true,
	"X-Api-Key":                           true,
	"X-Goog-Api-Key":                      true,
	"Host":                                true,
	"Connection":                          true,
	"Proxy-Connection":                    true,
	"Keep-Alive":                          true,
	"Proxy-Authenticate":                  true,
	"Te":                                  true,
	"Trailer":                             true,
	"Transfer-Encoding":                   true,
	"Upgrade":                             true,
	"Content-Length":                      true,
	"Traceparent":                         true,
	"X-Vertex-Ai-Llm-Request-Type":        true,
	"X-Vertex-Ai-Llm-Shared-Request-Type": true,
}

func isBlockedPassthroughHeader(name string) bool {
	canon := http.CanonicalHeaderKey(strings.TrimSpace(name))
	if canon == "" {
		return true
	}
	if blockedPassthroughHeaders[canon] {
		return true
	}
	return strings.HasPrefix(canon, "X-Candela-") || strings.HasPrefix(canon, "X-Goog-Iap-")
}

func connectionNominatedHeaders(h http.Header) map[string]bool {
	vals := h.Values("Connection")
	if len(vals) == 0 {
		return nil
	}
	var nominated map[string]bool
	for _, raw := range vals {
		for _, tok := range strings.Split(raw, ",") {
			canon := http.CanonicalHeaderKey(strings.TrimSpace(tok))
			if canon == "" {
				continue
			}
			if nominated == nil {
				nominated = make(map[string]bool)
			}
			nominated[canon] = true
		}
	}
	return nominated
}

func copyHeaderValues(src, dst http.Header, canon string) {
	vals := src.Values(canon)
	if len(vals) == 0 {
		return
	}
	cp := make([]string, len(vals))
	copy(cp, vals)
	dst[canon] = cp
}

func sanitizePassthroughHeaders(headers []string) []string {
	if len(headers) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(headers))
	out := make([]string, 0, len(headers))
	for _, raw := range headers {
		canon := http.CanonicalHeaderKey(strings.TrimSpace(raw))
		if canon == "" {
			continue
		}
		if isBlockedPassthroughHeader(canon) {
			slog.Warn("proxy: ignoring blocked passthrough header", "header", canon)
			continue
		}
		if !seen[canon] {
			seen[canon] = true
			out = append(out, canon)
		}
	}
	return out
}

func forwardHeaders(src *http.Request, dst *http.Request, provider string, managedAuth bool, extraHeaders ...string) {
	hopByHop := connectionNominatedHeaders(src.Header)

	// Only forward client Authorization for passthrough providers.
	// For providers where the proxy manages auth (TokenSource/RequestSigner),
	// skip forwarding to prevent client auth leaking if token fetch fails.
	if !managedAuth && !hopByHop["Authorization"] {
		if auth := src.Header.Get("Authorization"); auth != "" {
			dst.Header.Set("Authorization", auth)
		}
	}

	// Always forward these.
	for _, h := range []string{"Content-Type", "Accept"} {
		if hopByHop[h] {
			continue
		}
		if v := src.Header.Get(h); v != "" {
			dst.Header.Set(h, v)
		}
	}

	// W3C Trace Context — enables end-to-end distributed tracing.
	// We forward Tracestate as-is, but Traceparent is NOT forwarded
	// directly — instead, buildSpan constructs an updated traceparent
	// with the sidecar's span ID as the new parent. This is handled
	// after span ID generation. See setOutgoingTraceparent.
	if !hopByHop["Tracestate"] {
		if v := src.Header.Get("Tracestate"); v != "" {
			dst.Header.Set("Tracestate", v)
		}
	}

	// Provider-specific headers.
	switch provider {
	case "openai":
		// OpenAI uses Authorization: Bearer — already forwarded above.
	case "anthropic":
		// Anthropic via Vertex AI uses Authorization: Bearer (ADC token).
		// Direct API uses X-Api-Key. Forward both for flexibility.
		for _, h := range []string{"X-Api-Key", "Anthropic-Version", "Anthropic-Beta"} {
			if hopByHop[h] {
				continue
			}
			if v := src.Header.Get(h); v != "" {
				dst.Header.Set(h, v)
			}
		}
	case "anthropic-direct":
		// Native Anthropic Messages API — forward all required headers.
		// Claude Code requires anthropic-beta and anthropic-version to be forwarded.
		for _, h := range []string{"X-Api-Key", "Anthropic-Version", "Anthropic-Beta"} {
			if hopByHop[h] {
				continue
			}
			if v := src.Header.Get(h); v != "" {
				dst.Header.Set(h, v)
			}
		}
	case "anthropic-vertex":
		// Native Anthropic Messages API routed via Vertex AI.
		// Auth is handled by ADC TokenSource — no client API key needed.
		// DO NOT forward Anthropic-Version or Anthropic-Beta headers:
		// - anthropic_version is set in the body (vertex-2023-10-16)
		// - Anthropic-Beta headers cause Vertex AI to reject or silently
		//   ignore features like prompt caching.
	case "google", "gemini-vertex", "gemini-oai":
		// Preserve Google/Antigravity client attribution headers required by
		// Gemini Enterprise Gateway (User-Agent, X-Goog-Api-Client) and
		// enterprise cost attribution headers (X-Cost-Center).
		for _, h := range []string{"User-Agent", "X-Goog-Api-Client", "X-Cost-Center"} {
			if hopByHop[h] {
				continue
			}
			if v := src.Header.Get(h); v != "" {
				dst.Header.Set(h, v)
			}
		}
	}

	for _, h := range extraHeaders {
		canon := http.CanonicalHeaderKey(strings.TrimSpace(h))
		if isBlockedPassthroughHeader(canon) || hopByHop[canon] {
			continue
		}
		copyHeaderValues(src.Header, dst.Header, canon)
	}
}

// --- Request parsing (delegated to per-provider parsers) ---

func isStreamingRequest(provider string, body []byte) bool {
	return getParser(provider).IsStreaming(body)
}

func extractRequestInfo(provider string, body []byte) (model, content string) {
	return getParser(provider).ParseRequest(body)
}

func extractResponseInfo(provider string, body []byte) (content string, inputTokens, outputTokens int64) {
	return getParser(provider).ParseResponse(body)
}

func extractStreamingUsage(provider string, data []byte) (content string, inputTokens, outputTokens int64) {
	return getParser(provider).ParseStreamingResponse(data)
}

// --- Helpers ---

func toInt64(v interface{}) int64 {
	var result int64
	switch n := v.(type) {
	case float64:
		result = int64(n)
	case int64:
		result = n
	case json.Number:
		result, _ = n.Int64()
	default:
		return 0
	}
	// Token counts are always non-negative; clamp to 0 to guard against
	// malformed upstream responses (discovered by fuzzing).
	if result < 0 {
		return 0
	}
	return result
}

// isGoogleTelemetryPath matches background telemetry/metrics endpoints
// called by Antigravity Enterprise Gateway clients (e.g. POST /v1beta:recordMetrics).
func isGoogleTelemetryPath(path string) bool {
	return strings.HasPrefix(path, "/v1beta:") || strings.HasPrefix(path, "/v1beta1:")
}

// sanitizedQuery returns the query string to forward upstream.
// For passthrough providers (managedAuth == false), the raw query is
// preserved intact (e.g. ?key=... for gemini-direct).
// For managed-auth providers (ADC / SigV4), credentials like ?key= are
// stripped, while safe protocol parameters (such as alt=sse for Gemini
// streaming) are preserved.
func sanitizedQuery(rawQuery string, managedAuth bool) string {
	if rawQuery == "" {
		return ""
	}
	if !managedAuth {
		return rawQuery
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return ""
	}
	if alt := vals.Get("alt"); alt != "" {
		return "alt=" + url.QueryEscape(alt)
	}
	return ""
}

// isUtilityEndpoint returns true for API paths that are non-generative
// utility calls (e.g. count_tokens, tokenize). These endpoints don't
// produce chat completions, so parsing their response as one yields
// misleading 0-token spans. The proxy still forwards them transparently.
func isUtilityEndpoint(path string) bool {
	return strings.HasSuffix(path, "/count_tokens") ||
		strings.HasSuffix(path, ":countTokens") ||
		strings.HasSuffix(path, "/tokenize") ||
		strings.HasSuffix(path, "/models") ||
		path == "/v1/models"
}

// extractModelFromURLPath extracts a model name from a Google API URL path.
// Supports patterns like:
//
//	/v1beta/models/gemini-2.5-flash:generateContent → gemini-2.5-flash
//	/v1/models/gemini-2.5-pro:streamGenerateContent → gemini-2.5-pro
func extractModelFromURLPath(path string) string {
	const marker = "/models/"
	idx := strings.LastIndex(path, marker)
	if idx < 0 {
		return ""
	}
	rest := path[idx+len(marker):]
	// Strip the method suffix (e.g. ":generateContent").
	if colon := strings.Index(rest, ":"); colon >= 0 {
		rest = rest[:colon]
	}
	return rest
}

// pricingProvider maps proxy provider names to their cost calculator
// provider key. Most providers use their own name; aliases like
// "gemini-vertex" map to the canonical provider ("google") whose
// pricing table is authoritative.
func pricingProvider(provider string) string {
	switch provider {
	case "gemini-vertex", "gemini-oai":
		return "google"
	case "anthropic-vertex", "anthropic-direct", "anthropic-bedrock":
		return "anthropic"
	default:
		return provider
	}
}

// isServiceAccountID returns true for Google Cloud IAM service accounts.
// All SA emails end in .iam.gserviceaccount.com — the broader
// .gserviceaccount.com suffix includes legacy App Engine SAs that should
// not receive automatic SA treatment.
func isServiceAccountID(id string) bool {
	return strings.HasSuffix(id, ".iam.gserviceaccount.com")
}

func isVertexGeminiProvider(name string) bool {
	return name == "google" || name == "gemini-vertex" || name == "gemini-oai"
}

func (p *Proxy) resolveFlexPayGoForAttempt(
	r *http.Request,
	caller *auth.Identity,
	provider Provider,
	upstreamPath string,
	requestID string,
) (string, string, bool) {
	if !isVertexGeminiProvider(provider.Name) {
		return provider.UpstreamURL, upstreamPath, false
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get(flexPayGoSharedRequestTypeHeader)), flexPayGoFlexValue) {
		return provider.UpstreamURL, upstreamPath, false
	}

	flexAllowlist, allowGlobal := p.flexPayGoPolicy()
	if caller == nil {
		slog.Warn("flex paygo requested without caller identity; using standard paygo",
			"provider", provider.Name, "request_id", requestID)
		return provider.UpstreamURL, upstreamPath, false
	}

	saEmail := strings.ToLower(strings.TrimSpace(caller.EffectiveID()))
	if !strings.HasSuffix(saEmail, ".gserviceaccount.com") || flexAllowlist == nil || !flexAllowlist.IsAllowed(saEmail) {
		slog.Warn("flex paygo requested by non-allowlisted caller; using standard paygo",
			"provider", provider.Name, "is_sa", isServiceAccountID(saEmail), "request_id", requestID)
		return provider.UpstreamURL, upstreamPath, false
	}

	alreadyGlobal := isGlobalVertexTarget(provider.UpstreamURL, upstreamPath)
	if !allowGlobal && !alreadyGlobal {
		slog.Warn("flex paygo requested on non-global endpoint with flex_paygo_allow_global=false; using standard paygo",
			"provider", provider.Name, "sa_id", saEmail, "request_id", requestID)
		return provider.UpstreamURL, upstreamPath, false
	}

	effectiveURL := provider.UpstreamURL
	effectivePath := upstreamPath
	if allowGlobal {
		effectivePath = rewriteVertexLocationToGlobal(effectivePath)
		effectiveURL = rewriteVertexUpstreamToGlobal(effectiveURL)
	}
	return effectiveURL, effectivePath, true
}

func isVertexRegionalOrMultiRegionHost(hostname string) bool {
	h := strings.ToLower(hostname)
	if h == "" || h == "aiplatform.googleapis.com" {
		return false
	}
	if strings.HasSuffix(h, "-aiplatform.googleapis.com") {
		return true
	}
	return strings.HasPrefix(h, "aiplatform.") && strings.HasSuffix(h, ".rep.googleapis.com")
}

func hasNonGlobalLocationSegment(path string) bool {
	const marker = "/locations/"
	idx := strings.Index(path, marker)
	if idx == -1 {
		return false
	}
	afterMarker := path[idx+len(marker):]
	if slash := strings.IndexByte(afterMarker, '/'); slash != -1 {
		afterMarker = afterMarker[:slash]
	}
	return afterMarker != "" && afterMarker != "global"
}

func isGlobalVertexTarget(upstreamURL, upstreamPath string) bool {
	if u, err := url.Parse(upstreamURL); err == nil {
		host := strings.ToLower(u.Hostname())
		if isVertexRegionalOrMultiRegionHost(host) {
			return false
		}
		if host == "aiplatform.googleapis.com" {
			return !hasNonGlobalLocationSegment(upstreamPath)
		}
	}
	return strings.Contains(upstreamPath, "/locations/global/")
}

func rewriteVertexLocationToGlobal(path string) string {
	const marker = "/locations/"
	idx := strings.Index(path, marker)
	if idx == -1 {
		return path
	}
	afterMarker := idx + len(marker)
	slash := strings.IndexByte(path[afterMarker:], '/')
	if slash == -1 {
		if path[afterMarker:] == "" || path[afterMarker:] == "global" {
			return path
		}
		return path[:afterMarker] + "global"
	}
	if path[afterMarker:afterMarker+slash] == "global" {
		return path
	}
	return path[:afterMarker] + "global" + path[afterMarker+slash:]
}

func rewriteVertexUpstreamToGlobal(upstreamURL string) string {
	u, err := url.Parse(upstreamURL)
	if err != nil {
		return upstreamURL
	}
	if !isVertexRegionalOrMultiRegionHost(u.Hostname()) {
		return upstreamURL
	}
	u.Host = "aiplatform.googleapis.com"
	return u.String()
}
