// Package storage defines the TraceStore interface — the core storage abstraction
// in Candela. Every storage backend (DuckDB, SQLite, BigQuery) implements
// this interface.
package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/candelahq/candela/pkg/billing"
)

// ErrNotFound indicates that the requested resource does not exist.
// Store implementations should return this (or wrap it) for "not found" cases.
var ErrNotFound = errors.New("not found")

// ErrAlreadyExists indicates that a resource already exists (conflict).
// Store implementations should return this (or wrap it) for duplicate creation cases.
var ErrAlreadyExists = errors.New("already exists")

// userScopeKey is the context key for the current user's ID used for trace scoping.
type userScopeKey struct{}

// WithUserScope attaches a user ID to the context for storage-layer query scoping.
// Handlers call this before invoking GetTrace so backends can push authorization
// filtering to the database rather than fetching all data and checking post-hoc.
// An empty userID means "admin — no filter".
func WithUserScope(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, userScopeKey{}, userID)
}

// UserScopeFromContext retrieves the scoped user ID set by WithUserScope.
// Returns empty string if no scope is set (admin view or dev mode).
func UserScopeFromContext(ctx context.Context) string {
	v, _ := ctx.Value(userScopeKey{}).(string)
	return v
}

// User status constants.
const (
	StatusProvisioned = "provisioned"
	StatusActive      = "active"
	StatusInactive    = "inactive"
)

// User role constants.
const (
	RoleAdmin     = "admin"
	RoleDeveloper = "developer"
)

// EscapeLike escapes SQL LIKE wildcard characters (% and _) in user input.
// Without this, a search for "100%" would match "100", "1000", etc.
// Both DuckDB and SQLite use backslash as the ESCAPE character.
func EscapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// SpanKind mirrors the proto SpanKind enum for Go-native use.
type SpanKind int

const (
	SpanKindUnspecified SpanKind = iota
	SpanKindLLM
	SpanKindAgent
	SpanKindTool
	SpanKindRetrieval
	SpanKindEmbedding
	SpanKindChain
	SpanKindGeneral
)

// SpanStatus mirrors the proto SpanStatus enum.
type SpanStatus int

const (
	SpanStatusUnspecified SpanStatus = iota
	SpanStatusOK
	SpanStatusError
)

// GenAIAttributes holds LLM-specific attributes.
type GenAIAttributes struct {
	Model            string  `json:"model,omitempty"`
	Provider         string  `json:"provider,omitempty"`
	InputTokens      int64   `json:"input_tokens,omitempty"`
	OutputTokens     int64   `json:"output_tokens,omitempty"`
	TotalTokens      int64   `json:"total_tokens,omitempty"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
	Temperature      float64 `json:"temperature,omitempty"`
	MaxTokens        int64   `json:"max_tokens,omitempty"`
	TopP             float64 `json:"top_p,omitempty"`
	InputContent     string  `json:"input_content,omitempty"`
	OutputContent    string  `json:"output_content,omitempty"`
	ReasoningContent string  `json:"reasoning_content,omitempty" firestore:"reasoning_content,omitempty" bigquery:"reasoning_content"`

	// PromptTokens is the true prompt size: fresh input plus cache reads and
	// writes for additive providers, and the reported prompt for inclusive
	// ones. InputTokens is the cost-equivalent value, so the two differ.
	// CacheReadTokens/PromptTokens is the real cache hit share.
	PromptTokens int64 `json:"prompt_tokens,omitempty"`

	// Cache token breakdown (Anthropic prompt caching).
	// These are the RAW counts from the API — not cost-normalized.
	// InputTokens above is the cost-equivalent value (base + cache_read×0.1 + cache_creation×1.25).
	// Showing both lets developers see their cache hit rate and optimize prompts.
	CacheReadTokens     int64 `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int64 `json:"cache_creation_tokens,omitempty"`

	// ThinkingTokens is a subset of OutputTokens: the reasoning ("thinking")
	// tokens reported by the provider (Google thoughtsTokenCount or OpenAI
	// completion_tokens_details.reasoning_tokens).
	ThinkingTokens int64 `json:"thinking_tokens,omitempty"`

	// CacheCostUSD is the USD charged for the cache read and write tokens of
	// this request. The rest of CostUSD is what the fresh tokens cost.
	CacheCostUSD float64 `json:"cache_cost_usd,omitempty"`

	// Point-in-time pricing snapshot (USD per 1M tokens).
	// Recorded at request time so historical spans retain the rates
	// that were active, enabling cost auditing and re-derivation.
	InputRate  float64 `json:"input_rate,omitempty"`
	OutputRate float64 `json:"output_rate,omitempty"`

	// Discount snapshot: records the discounts that were active at request time.
	// DiscountPercent is the model-specific discount (0.0–1.0).
	// GlobalDiscount is the org-wide discount (0.0–1.0).
	DiscountPercent float64 `json:"discount_percent,omitempty" firestore:"discount_percent,omitempty" bigquery:"discount_percent"`
	GlobalDiscount  float64 `json:"global_discount,omitempty" firestore:"global_discount,omitempty" bigquery:"global_discount"`
}

// Span represents a single span in the storage layer.
type Span struct {
	SpanID        string            `json:"span_id"`
	TraceID       string            `json:"trace_id"`
	ParentSpanID  string            `json:"parent_span_id,omitempty"`
	Name          string            `json:"name"`
	Kind          SpanKind          `json:"kind"`
	Status        SpanStatus        `json:"status"`
	StatusMessage string            `json:"status_message,omitempty"`
	StartTime     time.Time         `json:"start_time"`
	EndTime       time.Time         `json:"end_time"`
	Duration      time.Duration     `json:"duration"`
	GenAI         *GenAIAttributes  `json:"gen_ai,omitempty"`
	Attributes    map[string]string `json:"attributes,omitempty"`
	ProjectID     string            `json:"project_id"`
	Environment   string            `json:"environment,omitempty"`
	ServiceName   string            `json:"service_name,omitempty"`
	UserID        string            `json:"user_id,omitempty"`
	SessionID     string            `json:"session_id,omitempty"`
	// TenantID identifies the downstream customer/tenant on whose behalf this LLM
	// call was made. Set via X-Candela-Tenant-Id header or W3C Baggage
	// (candela.tenant_id) for automatic propagation through ADK/OTel traces.
	TenantID   string            `json:"tenant_id,omitempty"`
	JobID      string            `json:"job_id,omitempty"`
	TraceGroup string            `json:"trace_group,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
}

// TraceSummary is a lightweight summary for list views.
type TraceSummary struct {
	TraceID         string        `json:"trace_id"`
	StartTime       time.Time     `json:"start_time"`
	Duration        time.Duration `json:"duration"`
	RootSpanName    string        `json:"root_span_name"`
	ProjectID       string        `json:"project_id"`
	Environment     string        `json:"environment"`
	SpanCount       int           `json:"span_count"`
	LLMCallCount    int           `json:"llm_call_count"`
	TotalTokens     int64         `json:"total_tokens"`
	TotalCostUSD    float64       `json:"total_cost_usd"`
	Status          SpanStatus    `json:"status"`
	PrimaryModel    string        `json:"primary_model"`
	PrimaryProvider string        `json:"primary_provider"`
	UserID          string        `json:"user_id,omitempty"`
	SessionID       string        `json:"session_id,omitempty"`
	TenantID        string        `json:"tenant_id,omitempty"`
	JobID           string        `json:"job_id,omitempty"`
	TraceGroup      string        `json:"trace_group,omitempty"`
}

// Trace is a complete trace with all spans.
type Trace struct {
	TraceID      string        `json:"trace_id"`
	StartTime    time.Time     `json:"start_time"`
	EndTime      time.Time     `json:"end_time"`
	Duration     time.Duration `json:"duration"`
	ProjectID    string        `json:"project_id"`
	Environment  string        `json:"environment"`
	SpanCount    int           `json:"span_count"`
	TotalTokens  int64         `json:"total_tokens"`
	TotalCostUSD float64       `json:"total_cost_usd"`
	RootSpanName string        `json:"root_span_name"`
	Spans        []Span        `json:"spans"`
	UserID       string        `json:"user_id,omitempty"`
	SessionID    string        `json:"session_id,omitempty"`
	TenantID     string        `json:"tenant_id,omitempty"`
	JobID        string        `json:"job_id,omitempty"`
	TraceGroup   string        `json:"trace_group,omitempty"`
}

// PageCursor encodes the keyset position for cursor-based pagination.
type PageCursor struct {
	Timestamp time.Time `json:"ts"`
	ID        string    `json:"id"`
	SortFloat *float64  `json:"sf,omitempty"`
	SortInt   *int64    `json:"si,omitempty"`
}

// EncodePageCursor serializes a cursor to a base64 page token.
func EncodePageCursor(c PageCursor) string {
	if c.SortFloat != nil && (math.IsNaN(*c.SortFloat) || math.IsInf(*c.SortFloat, 0)) {
		c.SortFloat = nil
	}
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodePageCursor deserializes a base64 page token to a cursor.
func DecodePageCursor(token string) (PageCursor, error) {
	if token == "" {
		return PageCursor{}, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return PageCursor{}, fmt.Errorf("invalid page token: %w", err)
	}
	var c PageCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return PageCursor{}, fmt.Errorf("invalid page token: %w", err)
	}
	if c.SortFloat != nil && (math.IsNaN(*c.SortFloat) || math.IsInf(*c.SortFloat, 0)) {
		return PageCursor{}, fmt.Errorf("invalid page token: non-finite sort value")
	}
	return c, nil
}

// TraceQuery defines filters for listing traces.
type TraceQuery struct {
	ProjectID   string
	Environment string
	StartTime   time.Time
	EndTime     time.Time
	Model       string
	Provider    string
	Status      SpanStatus
	Search      string
	OrderBy     string
	Descending  bool
	PageSize    int
	PageToken   string
	UserID      string // Filter by user (empty = all, for admins)
	SessionID   string // Filter by session (empty = all)
	TenantID    string // Filter by tenant (empty = all)
	JobID       string // Filter by job/experiment (empty = all)
	TraceGroup  string // Filter by trace group (empty = all)
}

// TraceResult is the paginated result of a trace query.
type TraceResult struct {
	Traces        []TraceSummary
	NextPageToken string
	TotalCount    int // Deprecated: may be zero for cursor-paginated results.
}

// SpanQuery defines filters for searching individual spans.
type SpanQuery struct {
	ProjectID    string
	StartTime    time.Time
	EndTime      time.Time
	Kind         SpanKind
	Model        string
	NameContains string
	PageSize     int
	PageToken    string
	UserID       string // Filter by user (empty = all, for admins)
	TenantID     string // Filter by tenant (empty = all)
	JobID        string // Filter by job/experiment (empty = all)
	TraceGroup   string // Filter by trace group (empty = all)
}

// SpanResult is the paginated result of a span query.
type SpanResult struct {
	Spans         []Span
	NextPageToken string
	TotalCount    int // Deprecated: may be zero for cursor-paginated results.
}

// UsageSummary holds aggregated usage metrics.
type UsageSummary struct {
	TotalTraces       int64
	TotalSpans        int64
	TotalLLMCalls     int64
	TotalInputTokens  int64
	TotalOutputTokens int64
	TotalCostUSD      float64
	AvgLatencyMs      float64
	ErrorRate         float64

	// Cache token aggregates — raw counts from provider APIs.
	// CacheReadTokens = tokens served from cache (cheap).
	// CacheCreationTokens = tokens written to cache (Anthropic: 1.25× base cost).
	TotalCacheReadTokens     int64
	TotalCacheCreationTokens int64

	// TotalPromptTokens is the sum of the true prompt sizes, so
	// TotalCacheReadTokens/TotalPromptTokens is the real cache hit share.
	TotalPromptTokens int64
	// TotalCacheCostUSD is what the cache tokens cost, in USD.
	TotalCacheCostUSD float64
	// TotalThinkingTokens is the sum of reasoning tokens (subset of TotalOutputTokens).
	TotalThinkingTokens int64
}

// UsageQuery defines filters for usage summary queries.
type UsageQuery struct {
	ProjectID   string
	Environment string
	StartTime   time.Time
	EndTime     time.Time
	UserID      string // Filter by user (empty = all, for admins)
	TenantID    string // Filter by tenant (empty = all)
}

// UserUsageSummary is a per-user aggregation for the team leaderboard.
type UserUsageSummary struct {
	UserID       string  `json:"user_id"`
	CallCount    int64   `json:"call_count"`
	TotalTokens  int64   `json:"total_tokens"`
	CostUSD      float64 `json:"cost_usd"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
	TopModel     string  `json:"top_model"`
}

// TenantUsageSummary is a per-tenant aggregation for the tenant cost leaderboard.
// TenantID values come from X-Candela-Tenant-Id headers or W3C Baggage
// (candela.tenant_id) set by multitenant applications.
type TenantUsageSummary struct {
	TenantID     string  `json:"tenant_id"`
	CallCount    int64   `json:"call_count"`
	TotalTokens  int64   `json:"total_tokens"`
	CostUSD      float64 `json:"cost_usd"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
	TopModel     string  `json:"top_model"`
}

// ModelUsage holds per-model aggregated metrics.
type ModelUsage struct {
	Model        string
	Provider     string
	CallCount    int64
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64
	AvgLatencyMs float64

	// Cache token aggregates per model — raw counts from provider APIs.
	// Populated by CombinedUsageReader; zero when fetched via GetModelBreakdown.
	CacheReadTokens     int64
	CacheCreationTokens int64
	// PromptTokens and CacheCostUSD aggregate the per-request values.
	PromptTokens   int64
	CacheCostUSD   float64
	ThinkingTokens int64
}

type JobUsageSummary struct {
	JobID        string  `json:"job_id"`
	CallCount    int64   `json:"call_count"`
	TotalTokens  int64   `json:"total_tokens"`
	CostUSD      float64 `json:"cost_usd"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
	TopModel     string  `json:"top_model"`
}

// SpanWriter is a write-only destination for spans.
// Any backend that can receive spans implements this — databases, Pub/Sub,
// S3 archivers, webhook forwarders, etc.
type SpanWriter interface {
	// IngestSpans writes a batch of spans to the destination.
	IngestSpans(ctx context.Context, spans []Span) error

	// Close releases any resources held by the writer.
	Close() error
}

// SpanReader serves the dashboard and API — it can query stored spans.
// Only backends that support querying implement this (databases).
type SpanReader interface {
	// GetTrace retrieves a single trace with all its spans.
	GetTrace(ctx context.Context, traceID string) (*Trace, error)

	// QueryTraces returns a paginated list of trace summaries.
	QueryTraces(ctx context.Context, q TraceQuery) (*TraceResult, error)

	// SearchSpans searches for individual spans matching criteria.
	SearchSpans(ctx context.Context, q SpanQuery) (*SpanResult, error)

	// GetUsageSummary returns aggregated usage metrics.
	GetUsageSummary(ctx context.Context, q UsageQuery) (*UsageSummary, error)

	// GetModelBreakdown returns usage broken down by model.
	GetModelBreakdown(ctx context.Context, q UsageQuery) ([]ModelUsage, error)

	// GetUserLeaderboard returns per-user usage ranked by cost (admin only).
	GetUserLeaderboard(ctx context.Context, q UsageQuery, limit int) ([]UserUsageSummary, error)

	// GetTenantLeaderboard returns per-tenant LLM cost aggregations ranked by
	// cost (admin only). TenantIDs are set by multitenant applications via
	// X-Candela-Tenant-Id header or W3C Baggage (candela.tenant_id).
	GetTenantLeaderboard(ctx context.Context, q UsageQuery, limit int) ([]TenantUsageSummary, error)
	GetJobLeaderboard(ctx context.Context, q UsageQuery, limit int) ([]JobUsageSummary, error)

	// Ping verifies that the storage backend is reachable.
	Ping(ctx context.Context) error

	// Close releases any resources held by the reader.
	Close() error
}

// CombinedUsageReader is an optional interface that storage backends can
// implement to fetch a usage summary and per-model breakdown in a single
// query instead of two separate queries. This is particularly beneficial
// for columnar analytics engines (BigQuery, Databricks, Athena) where each
// query job has fixed overhead.
//
// Backends that do not implement this interface will fall back to calling
// GetUsageSummary + GetModelBreakdown concurrently.
type CombinedUsageReader interface {
	GetUsageWithModelBreakdown(ctx context.Context, q UsageQuery) (*UsageSummary, []ModelUsage, error)
}

// TraceStore combines read and write capabilities.
// Embedded databases (DuckDB, SQLite) implement this. In production,
// the write side (BigQuery Storage Write API) and read side (BigQuery SQL)
// may be separate implementations wired to separate SpanWriter/SpanReader consumers.
type TraceStore interface {
	SpanWriter
	SpanReader
}

// OutboxSpan represents a serialized span waiting to be synced upstream.
type OutboxSpan struct {
	SpanID       string
	PayloadJSON  string
	AttemptCount int
	CreatedAt    time.Time
}

// SyncStore is implemented by local embedded databases (DuckDB, SQLite)
// to support offline store-and-forward syncing to a centralized proxy.
type SyncStore interface {
	// GetOutboxSpans retrieves a batch of spans from the local sync outbox.
	GetOutboxSpans(ctx context.Context, limit int) ([]OutboxSpan, error)
	// DeleteOutboxSpans deletes a batch of successfully synced spans.
	DeleteOutboxSpans(ctx context.Context, spanIDs []string) error
	// IncrementOutboxAttempt increments the attempt count for failed spans.
	IncrementOutboxAttempt(ctx context.Context, spanIDs []string) error
	// PruneLocalSpans deletes local traces keeping only the specified number of most recent traces to save disk space.
	PruneLocalSpans(ctx context.Context, keepCount int) error
}

type AnnotationType int

const (
	AnnotationTypeUnspecified AnnotationType = iota
	AnnotationTypeOutcome
	AnnotationTypeLabel
	AnnotationTypeMetric
)

type Annotation struct {
	ID          string         `json:"id"`
	TraceID     string         `json:"trace_id"`
	Type        AnnotationType `json:"type"`
	Success     bool           `json:"success,omitempty"`
	Score       float64        `json:"score,omitempty"`
	Label       string         `json:"label,omitempty"`
	Reviewer    string         `json:"reviewer,omitempty"`
	MetricName  string         `json:"metric_name,omitempty"`
	MetricValue float64        `json:"metric_value,omitempty"`
	Comment     string         `json:"comment,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
}
type AnnotationStore interface {
	CreateAnnotation(ctx context.Context, a *Annotation) error
	ListAnnotations(ctx context.Context, traceID string, typeFilter AnnotationType) ([]*Annotation, error)
	Close() error
}

// --- Project & API Key Management ---

// Project is a top-level organizational unit in Candela.
type Project struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Environment string    `json:"environment,omitempty"` // default env for all spans in the project
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// APIKey authenticates ingestion and queries for a project.
type APIKey struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"project_id"`
	Name      string    `json:"name"`
	KeyHash   string    `json:"-"`          // bcrypt hash (never exposed)
	KeyPrefix string    `json:"key_prefix"` // first 8 chars for identification
	Active    bool      `json:"active"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// ProjectStore manages projects and API keys.
type ProjectStore interface {
	// CreateProject creates a new project.
	CreateProject(ctx context.Context, p Project) (*Project, error)

	// GetProject retrieves a project by ID.
	GetProject(ctx context.Context, id string) (*Project, error)

	// ListProjects returns all projects.
	ListProjects(ctx context.Context, limit, offset int) ([]Project, int, error)

	// UpdateProject updates a project's mutable fields (name, description, environment).
	UpdateProject(ctx context.Context, p Project) (*Project, error)

	// DeleteProject removes a project and its API keys.
	DeleteProject(ctx context.Context, id string) error

	// CreateAPIKey creates a new API key for a project.
	// Returns the full key only at creation time.
	CreateAPIKey(ctx context.Context, key APIKey, fullKey string) (*APIKey, error)

	// ListAPIKeys returns all keys for a project.
	ListAPIKeys(ctx context.Context, projectID string) ([]APIKey, error)

	// RevokeAPIKey deactivates an API key.
	RevokeAPIKey(ctx context.Context, id string) error

	// ValidateAPIKey checks a raw key against stored hashes. Returns the key record if valid.
	ValidateAPIKey(ctx context.Context, rawKey string) (*APIKey, error)
}

// --- Multi-User Management ---

// UserRecord is the Go representation of a Candela user for the store layer.
// Pointer fields (DisplayName, RateLimit) can be set to a non-nil zero value
// to explicitly clear that field — nil means "leave unchanged" in UpdateUser.
//
// Note: firestore:" tags are intentionally absent. Firestore serialization is
// the Firestore backend’s concern; this struct is shared across all backends.
type UserRecord struct {
	ID           string    `json:"id"`
	Email        string    `json:"email"`
	DisplayName  *string   `json:"display_name,omitempty"` // nil = unchanged in UpdateUser
	Role         string    `json:"role,omitempty"`         // "developer" or "admin"
	Status       string    `json:"status,omitempty"`       // "provisioned", "active", "inactive"
	AccessTags   []string  `json:"access_tags,omitempty"`  // freeform tags gating model access
	CreatedAt    time.Time `json:"created_at,omitempty"`
	LastSeenAt   time.Time `json:"last_seen_at,omitempty"`
	LastActiveAt time.Time `json:"last_active_at,omitempty"` // last proxy/API token usage
	RateLimit    *int      `json:"rate_limit,omitempty"`     // nil = unchanged; &0 = clear to default
}

// BudgetRecord is a type alias for billing.BudgetRecord.
// The canonical type lives in pkg/billing; this alias preserves backward
// compatibility for existing code that references storage.BudgetRecord.
type BudgetRecord = billing.BudgetRecord

// GrantRecord is a type alias for billing.GrantRecord.
type GrantRecord = billing.GrantRecord

// Note: GrantRecord.Remaining() is defined on the canonical type in pkg/billing.

// AuditRecord is the Go representation of an admin audit log entry.
type AuditRecord struct {
	ID         string    `json:"id"`
	UserID     string    `json:"user_id"`
	ActorEmail string    `json:"actor_email"`
	Action     string    `json:"action"`
	Details    string    `json:"details"`
	Timestamp  time.Time `json:"timestamp"`
}

// BudgetCheckResult is a type alias for billing.BudgetCheckResult.
type BudgetCheckResult = billing.BudgetCheckResult

// ModelLimitRecord is a type alias for billing.ModelLimitRecord.
type ModelLimitRecord = billing.ModelLimitRecord

// DailySpendRecord is a type alias for billing.DailySpendRecord.
type DailySpendRecord = billing.DailySpendRecord

// UserStore manages users, budgets, grants, audit, and rate limits.
// Implemented by firestoredb for production.
type UserStore interface {
	// ── User CRUD ──

	// CreateUser pre-provisions a new user.
	CreateUser(ctx context.Context, user *UserRecord) error

	// GetUser retrieves a user by ID.
	GetUser(ctx context.Context, id string) (*UserRecord, error)

	// GetUserByEmail retrieves a user by email (for IAP first-login lookup).
	GetUserByEmail(ctx context.Context, email string) (*UserRecord, error)

	// GetUsers retrieves a map of users by their IDs for batch processing.
	GetUsers(ctx context.Context, ids []string) (map[string]*UserRecord, error)

	// ListUsers returns all users, optionally filtered by status.
	ListUsers(ctx context.Context, statusFilter string, limit, offset int) ([]*UserRecord, int, error)

	// UpdateUser modifies mutable fields.
	UpdateUser(ctx context.Context, user *UserRecord) error

	// TouchLastSeen updates the user's last_seen_at timestamp (web/dashboard login).
	TouchLastSeen(ctx context.Context, id string) error

	// TouchLastActive updates the user's last_active_at timestamp (proxy/API token usage).
	TouchLastActive(ctx context.Context, id string) error

	// DeleteUser permanently removes a user and all subcollections.
	DeleteUser(ctx context.Context, id string) error

	// ── Budgets ──

	// SetBudget creates or updates a user's recurring budget.
	SetBudget(ctx context.Context, budget *BudgetRecord) error

	// GetBudget returns the current-period budget for a user.
	GetBudget(ctx context.Context, userID string) (*BudgetRecord, error)

	// ResetSpend zeroes a user's current-period spend (emergency override).
	ResetSpend(ctx context.Context, userID string) error

	// GetSpendHistory returns daily spend totals for the last N days (#719).
	// Used for budget forecasting. Days with no spend may be omitted.
	GetSpendHistory(ctx context.Context, userID string, days int) ([]DailySpendRecord, error)

	// ── Grants ──

	// CreateGrant issues a one-time bonus budget.
	CreateGrant(ctx context.Context, grant *GrantRecord) error

	// ListGrants returns grants for a user, optionally only active ones.
	ListGrants(ctx context.Context, userID string, activeOnly bool) ([]*GrantRecord, error)

	// RevokeGrant cancels an active grant by setting its expiry to now.
	RevokeGrant(ctx context.Context, userID, grantID string) error

	// GetGrant returns a specific grant by ID.
	GetGrant(ctx context.Context, userID, grantID string) (*GrantRecord, error)

	// ── Model Limits (#721) ──

	// SetModelLimit creates or updates a per-user per-model daily spend limit.
	SetModelLimit(ctx context.Context, limit *ModelLimitRecord) error

	// GetModelLimits returns all model limits for a user.
	GetModelLimits(ctx context.Context, userID string) ([]*ModelLimitRecord, error)

	// DeleteModelLimit removes a per-user model limit.
	DeleteModelLimit(ctx context.Context, userID, modelPrefix string) error

	// ── Budget Enforcement ──

	// CheckBudget evaluates whether an estimated cost is within the user's budget.
	// This is a read-only pre-flight check.
	CheckBudget(ctx context.Context, userID string, estimatedCostUSD float64) (*BudgetCheckResult, error)

	// DeductSpend subtracts actual cost from the user's budget using the
	// budget-first waterfall: recurring budget → active grants (earliest-expiring first).
	// Grants absorb overflow when the budget is exhausted.
	// This must be transactional.
	DeductSpend(ctx context.Context, userID string, costUSD float64, tokens int64) error

	// ── Task Budgets ──

	// CreateTaskBudget creates an ephemeral budget for a single agent task.
	CreateTaskBudget(ctx context.Context, budget *TaskBudget) error

	// GetTaskBudget returns the task budget for a given task ID.
	GetTaskBudget(ctx context.Context, taskID string) (*TaskBudget, error)

	// DeleteTaskBudget removes a task budget (typically when the task completes).
	DeleteTaskBudget(ctx context.Context, taskID string) error

	// CheckTaskBudget evaluates whether an estimated cost is within the task's budget.
	CheckTaskBudget(ctx context.Context, taskID string, estimatedCostUSD float64) (*TaskBudgetCheckResult, error)

	// DeductTaskSpend atomically increments the spent_usd on a task budget.
	DeductTaskSpend(ctx context.Context, taskID string, costUSD float64) error

	// ── Rate Limiting ──

	// CheckRateLimit atomically increments and checks the current-minute counter.
	// Returns (allowed, currentCount, limit).
	CheckRateLimit(ctx context.Context, userID string) (bool, int, int, error)

	// ── Audit ──

	// LogAction records an admin action in the user's audit subcollection.
	LogAction(ctx context.Context, entry *AuditRecord) error

	// LogGlobalAction records an audit entry in a global collection that
	// persists even after the target user is deleted. Use this for
	// destructive actions like user deletion.
	LogGlobalAction(ctx context.Context, entry *AuditRecord) error

	// ListAuditLog returns the audit trail for a user.
	ListAuditLog(ctx context.Context, userID string, limit int) ([]*AuditRecord, error)

	// Close releases resources.
	Close() error
}

// TaskBudget is a type alias for billing.TaskBudget.
type TaskBudget = billing.TaskBudget

// TaskBudgetCheckResult is a type alias for billing.TaskBudgetCheckResult.
type TaskBudgetCheckResult = billing.TaskBudgetCheckResult

// BudgetAlert is a type alias for billing.BudgetAlert.
type BudgetAlert = billing.BudgetAlert

// Notifier is a type alias for billing.Notifier.
type Notifier = billing.Notifier

// --- Server-side BFF Sessions ---

// Session represents an opaque server-side BFF authentication session.
// Only the cryptographic hash (SHA-256 hex) of the session cookie is stored.
type Session struct {
	IDHash    string    `json:"-"`
	UserID    string    `json:"user_id"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// SessionStore manages opaque server-side BFF sessions.
type SessionStore interface {
	CreateSession(ctx context.Context, sess *Session) error
	GetSession(ctx context.Context, idHash string) (*Session, error)
	DeleteSession(ctx context.Context, idHash string) error
	DeleteExpiredSessions(ctx context.Context) (int64, error)
}

// --- User-Scoped Revocable CLI Tokens ---

// CLIToken represents a revocable user-scoped bearer token minted via the BFF
// browser-to-CLI login flow or the self-service /api/v1/cli-tokens endpoint.
// Only the SHA-256 hash of the raw token is persisted.
type CLIToken struct {
	ID          string     `json:"id"`
	TokenHash   string     `json:"-"`
	TokenPrefix string     `json:"token_prefix"`
	UserID      string     `json:"user_id"`
	Email       string     `json:"email"`
	Name        string     `json:"name"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt   time.Time  `json:"expires_at"`
}

// CLIAuthCode represents a short-lived, single-use PKCE authorization code
// issued by GET /auth/cli-login and consumed by POST /auth/cli-token.
type CLIAuthCode struct {
	CodeHash      string
	UserID        string
	Email         string
	Name          string
	RedirectURI   string
	CodeChallenge string
	ExpiresAt     time.Time
	CreatedAt     time.Time
}

// CLITokenStore manages revocable user-scoped CLI tokens and short-lived PKCE
// authorization codes used for browser-to-CLI login.
type CLITokenStore interface {
	CreateCLIToken(ctx context.Context, tok *CLIToken) error
	GetCLIToken(ctx context.Context, tokenHash string) (*CLIToken, error)
	GetCLITokenByID(ctx context.Context, id string) (*CLIToken, error)
	ListCLITokens(ctx context.Context, userID string) ([]*CLIToken, error)
	TouchCLITokenLastUsed(ctx context.Context, tokenHash string, at time.Time) error
	DeleteCLIToken(ctx context.Context, id string) error
	DeleteExpiredCLITokens(ctx context.Context) (int64, error)

	CreateCLIAuthCode(ctx context.Context, code *CLIAuthCode) error
	ConsumeCLIAuthCode(ctx context.Context, codeHash string) (*CLIAuthCode, error)
	DeleteExpiredCLIAuthCodes(ctx context.Context) (int64, error)
}

// --- Durable Spend Outbox ---

// SpendRecord represents a single failed spend deduction waiting for retry.
type SpendRecord struct {
	ID           string
	UserID       string
	TaskID       string // optional: from X-Candela-Job-Id header
	CostUSD      float64
	Tokens       int64
	AttemptCount int
	CreatedAt    time.Time
}

// SpendOutbox defines the durable queue contract for retrying failed DeductSpend calls.
type SpendOutbox interface {
	Enqueue(ctx context.Context, rec SpendRecord) error
	Peek(ctx context.Context, limit int) ([]SpendRecord, error)
	Delete(ctx context.Context, ids []string) error
	IncrementAttempt(ctx context.Context, ids []string) error
	RetryLater(ctx context.Context, id string, currentAttempt int) error
	Pending(ctx context.Context) (int64, error)
	Close() error
}
