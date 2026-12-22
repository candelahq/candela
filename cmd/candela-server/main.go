// Candela server — single-binary backend serving ConnectRPC (for the UI) and
// handling span ingestion. DuckDB by default for local dev, BigQuery
// for production.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	_ "go.uber.org/automaxprocs" // automatically sets GOMAXPROCS from container CPU quota
	_ "time/tzdata"              // Embed timezone database for scratch/distroless containers

	"cloud.google.com/go/compute/metadata"
	"cloud.google.com/go/firestore"
	firebase "firebase.google.com/go/v4"
	"github.com/go-sql-driver/mysql"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"gopkg.in/yaml.v3"

	connect "connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/candelahq/candela/gen/go/candela/v1/candelav1connect"
	"github.com/candelahq/candela/pkg/anomaly"
	"github.com/candelahq/candela/pkg/audit"
	"github.com/candelahq/candela/pkg/auth"
	"github.com/candelahq/candela/pkg/catalog"
	"github.com/candelahq/candela/pkg/connecthandlers"
	"github.com/candelahq/candela/pkg/costcalc"
	"github.com/candelahq/candela/pkg/forecast"
	"github.com/candelahq/candela/pkg/leaderboard"
	"github.com/candelahq/candela/pkg/modellimits"
	"github.com/candelahq/candela/pkg/notify"
	candelaotel "github.com/candelahq/candela/pkg/otel"
	"github.com/candelahq/candela/pkg/processor"
	"github.com/candelahq/candela/pkg/proxy"
	"github.com/candelahq/candela/pkg/proxy/spendoutbox"
	"github.com/candelahq/candela/pkg/storage"
	bqstore "github.com/candelahq/candela/pkg/storage/bigquery"
	dorisstore "github.com/candelahq/candela/pkg/storage/doris"
	duckdbstore "github.com/candelahq/candela/pkg/storage/duckdb"
	firestorestore "github.com/candelahq/candela/pkg/storage/firestoredb"
	otlpexporter "github.com/candelahq/candela/pkg/storage/otlpexporter"
	pgstore "github.com/candelahq/candela/pkg/storage/postgres"
	"github.com/candelahq/candela/pkg/storage/projectdb"
	sqlitestore "github.com/candelahq/candela/pkg/storage/sqlite"
	tieredstore "github.com/candelahq/candela/pkg/storage/tiered"
	"github.com/candelahq/candela/pkg/taskbudgets"
	"github.com/candelahq/candela/pkg/taskspend"
)

// ProviderConfig defines a custom LLM provider added via YAML config.
// This allows adding new providers without code changes.
type ProviderConfig struct {
	Name        string   `yaml:"name"`
	UpstreamURL string   `yaml:"upstream_url"`
	AuthHeader  string   `yaml:"auth_header"`  // e.g., "Authorization", "x-api-key"
	AuthEnvVar  string   `yaml:"auth_env_var"` // env var for API key
	Enabled     *bool    `yaml:"enabled"`      // nil = default (enabled)
	Models      []string `yaml:"models"`       // Model IDs routed to this provider via /v1/ compat routes
}

// Config holds the server configuration.
type Config struct {
	CustomProviders   []ProviderConfig `yaml:"custom_providers"`
	DisabledProviders []string         `yaml:"disabled_providers"`
	Server            struct {
		Host      string `yaml:"host"`
		Port      int    `yaml:"port"`
		AdminAddr string `yaml:"admin_addr"`
	} `yaml:"server"`
	Storage struct {
		Backend string `yaml:"backend"`
		DuckDB  struct {
			Path string `yaml:"path"` // e.g. "candela.duckdb"
		} `yaml:"duckdb"`
		SQLite struct {
			Path string `yaml:"path"` // e.g. "candela.db" or ":memory:"
			DSN  string `yaml:"dsn"`  // alias for path
		} `yaml:"sqlite"`
		BigQuery struct {
			ProjectID string `yaml:"project_id"`
			Dataset   string `yaml:"dataset"`
			Table     string `yaml:"table"`
			Location  string `yaml:"location"`
		} `yaml:"bigquery"`
		Postgres PostgresConfig `yaml:"postgres"`
		Doris    DorisConfig    `yaml:"doris"`
	} `yaml:"storage"`
	Proxy struct {
		Enabled             bool                     `yaml:"enabled"`
		ProjectID           string                   `yaml:"project_id"`
		Providers           []string                 `yaml:"providers"`               // e.g. ["openai", "google", "anthropic", "anthropic-direct", "gemini-oai"]
		MaxRequestCost      float64                  `yaml:"max_request_cost_usd"`    // Per-request cost cap (0 = disabled)
		DailyLimits         []proxy.SpendLimitConfig `yaml:"daily_limits"`            // Per-model daily spend limits
		Policy              *proxy.PolicyConfig      `yaml:"policy"`                  // Model allowlist policy (#207)
		MaxIdleConns        int                      `yaml:"max_idle_conns"`          // Total idle connections across all hosts
		MaxIdleConnsPerHost int                      `yaml:"max_idle_conns_per_host"` // Idle connections per upstream host
		MaxConnsPerHost     int                      `yaml:"max_conns_per_host"`      // Hard cap per upstream host
		MaxContentLen       int                      `yaml:"max_content_len"`         // Max body/content len in bytes (#708)
		IncludeContent      bool                     `yaml:"include_content"`         // Zero-PHI default: false omits prompt/completion/reasoning content
		MaxRequestBodyBytes int64                    `yaml:"max_request_body_bytes"`  // Max incoming request body size in bytes (default: 32 MiB)
		PassthroughHeaders  []string                 `yaml:"passthrough_headers"`     // Extra header names forwarded upstream
		LMStudio            struct {
			Enabled bool                `yaml:"enabled"`
			Port    int                 `yaml:"port"`
			Models  []proxy.CompatModel `yaml:"models"`
		} `yaml:"lmstudio"`
		AWS struct {
			Region  string `yaml:"region"`
			Profile string `yaml:"profile"`
		} `yaml:"aws"`
		VertexAI VertexAIConfig `yaml:"vertex_ai"`
	} `yaml:"proxy"`
	Catalog CatalogConfig `yaml:"catalog"`
	CORS    struct {
		AllowedOrigins []string `yaml:"allowed_origins"` // e.g. ["http://localhost:3000"]
	} `yaml:"cors"`
	Worker struct {
		BatchSize     int    `yaml:"batch_size"`
		FlushInterval string `yaml:"flush_interval"`
	} `yaml:"worker"`
	Auth struct {
		DevMode                          bool                 `yaml:"dev_mode"`                             // If true, skip auth validation
		AllowedServiceAccounts           []string             `yaml:"allowed_service_accounts"`             // SAs allowed to proxy — deny all if empty
		TaskBudgetAllowedServiceAccounts []string             `yaml:"task_budget_allowed_service_accounts"` // SAs allowed to create/delete task budgets — deny all if empty
		Resolvers                        []auth.ResolverEntry `yaml:"resolvers"`                            // Config-driven resolver chain (#764)
		BFF                              auth.BFFConfig       `yaml:"bff"`                                  // Generic OIDC Backend-for-Frontend session auth
		AutoProvisionUsers               bool                 `yaml:"auto_provision_users"`                 // Auto-create human OIDC users on first request
		DefaultUserDailyBudgetUSD        float64              `yaml:"default_user_daily_budget_usd"`        // Default daily budget for auto-provisioned human users
		AdminRoleClaim                   string               `yaml:"admin_role_claim"`                     // JWT/ID-token claim carrying admin role
		AdminRoleValue                   string               `yaml:"admin_role_value"`                     // Claim value granting admin role
		CLITokenTTLDays                  int                  `yaml:"cli_token_ttl_days"`                   // Default TTL for BFF-minted CLI tokens (default: 30, max: 90)
	} `yaml:"auth"`
	Firestore struct {
		Enabled    bool   `yaml:"enabled"`
		ProjectID  string `yaml:"project_id"`
		DatabaseID string `yaml:"database_id"` // e.g. "candela" or "(default)"
	} `yaml:"firestore"`
	UserStore struct {
		Backend string `yaml:"backend"` // "firestore", "postgres", "sqlite", "none"
		Path    string `yaml:"path"`    // SQLite path (default: "candela-users.db")
	} `yaml:"user_store"`
	ProjectStore struct {
		Backend string `yaml:"backend"` // "sqlite" (default) or "postgres"
		Path    string `yaml:"path"`    // SQLite path (default: "candela-projects.db")
	} `yaml:"project_store"`
	Pricing costcalc.PricingConfig `yaml:"pricing"`
	Users   struct {
		DefaultDailyBudgetUSD float64 `yaml:"default_daily_budget_usd"` // auto-assigned to new users (0 = no default)
	} `yaml:"users"`
	ServiceAccounts struct {
		DefaultDailyBudgetUSD float64 `yaml:"default_daily_budget_usd"` // auto-assigned to SAs without a budget (default: 10.0)
		StrictBudget          bool    `yaml:"strict_budget"`            // Fail closed with 503 if SA budget auto-provisioning fails
	} `yaml:"service_accounts"`
	Sinks struct {
		OTLP struct {
			Enabled        bool              `yaml:"enabled"`
			Required       bool              `yaml:"required"`        // if true, fail startup on init error
			Endpoint       string            `yaml:"endpoint"`        // e.g. "http://localhost:4318"
			Protocol       string            `yaml:"protocol"`        // "http" (default) or "grpc"
			Headers        map[string]string `yaml:"headers"`         // optional auth headers
			Insecure       bool              `yaml:"insecure"`        // skip TLS verification
			Compression    string            `yaml:"compression"`     // "gzip" (default) or "none"
			TimeoutSec     int               `yaml:"timeout_sec"`     // per-export timeout (default: 30)
			IncludeContent bool              `yaml:"include_content"` // Zero-PHI default: false omits prompt/completion attributes
		} `yaml:"otlp"`
	} `yaml:"sinks"`
	Budget struct {
		Timezone string `yaml:"timezone"` // IANA timezone for budget period reset (default: UTC)
	} `yaml:"budget"`
	Notifications struct {
		SlackWebhookURL string               `yaml:"slack_webhook_url"` // Slack incoming webhook URL
		Webhook         notify.WebhookConfig `yaml:"webhook"`           // Generic webhook notifier
	} `yaml:"notifications"`
	AWS struct {
		Region  string `yaml:"region"`
		Profile string `yaml:"profile"`
	} `yaml:"aws"`
}

// CatalogConfig holds model catalog configuration.
type CatalogConfig struct {
	Backend   string                 `yaml:"backend"`   // "config" (default), "firestore", "postgres"
	SeedFile  string                 `yaml:"seed_file"` // Optional YAML/JSON catalog seed file synced on startup & refresh
	Firestore FirestoreCatalogConfig `yaml:"firestore"`
	Postgres  PostgresCatalogConfig  `yaml:"postgres"`
}

// PostgresCatalogConfig holds Postgres-specific catalog settings.
type PostgresCatalogConfig struct {
	DSN string `yaml:"dsn"` // Optional; falls back to storage.postgres.dsn / CANDELA_POSTGRES_DSN
}

// PostgresConfig holds PostgreSQL storage and pool configuration.
type PostgresConfig struct {
	DSN               string `yaml:"dsn"`
	MaxConns          int32  `yaml:"max_conns"`
	MinConns          int32  `yaml:"min_conns"`
	RetentionDays     int    `yaml:"retention_days"`
	UserCacheTTL      string `yaml:"user_cache_ttl"`
	IncludeContent    bool   `yaml:"include_content"`
	DisablePartitions bool   `yaml:"disable_partitions"`
}

// DorisConfig holds Apache Doris Stream Load + MySQL reader + backfill settings.
type DorisConfig struct {
	FEURL                string `yaml:"fe_url"`
	ReaderDSN            string `yaml:"reader_dsn"`
	Database             string `yaml:"database"`
	Table                string `yaml:"table"`
	Username             string `yaml:"username"`
	Password             string `yaml:"password"`
	AllowedBEHostPattern string `yaml:"allowed_be_host_pattern"`
	FlushInterval        string `yaml:"flush_interval"`
	FlushRows            int    `yaml:"flush_rows"`
	FlushBytes           int    `yaml:"flush_bytes"`
	GroupCommit          string `yaml:"group_commit"`
	RequestTimeout       string `yaml:"request_timeout"`
	MaxOpenConns         int    `yaml:"max_open_conns"`
	MaxIdleConns         int    `yaml:"max_idle_conns"`
	BackfillInterval     string `yaml:"backfill_interval"`
	BackfillBatchSize    int    `yaml:"backfill_batch_size"`
	HotWindowDays        int    `yaml:"hot_window_days"`
}

// FirestoreCatalogConfig holds Firestore-specific catalog settings.
type FirestoreCatalogConfig struct {
	Collection string `yaml:"collection"`  // Firestore collection name (default: "model_catalog")
	ProjectID  string `yaml:"project_id"`  // GCP project (defaults to server's project_id)
	DatabaseID string `yaml:"database_id"` // Firestore database ID (default: "(default)")
}

// ProviderOverride holds per-provider Vertex AI configuration overrides.
type ProviderOverride struct {
	Region   string `yaml:"region"`   // Regional override (e.g. "us-central1" for Mistral)
	Endpoint string `yaml:"endpoint"` // Full endpoint URL override (e.g. "https://us-central1-aiplatform.googleapis.com")
}

// VertexAIConfig holds Vertex AI regional, residency, and Flex PayGo settings.
type VertexAIConfig struct {
	ProjectID                string   `yaml:"project_id"`                  // GCP project for Vertex AI
	Region                   string   `yaml:"region"`                      // default region (e.g. "us-central1", "us")
	StrictResidency          bool     `yaml:"strict_residency"`            // Reject/clamp "global" catalog & override routes when region != "global"
	FlexPayGoServiceAccounts []string `yaml:"flex_paygo_service_accounts"` // SAs permitted to forward Vertex Flex PayGo headers
	FlexPayGoAllowGlobal     bool     `yaml:"flex_paygo_allow_global"`     // Allow allowlisted Flex PayGo requests to route per-request to global
	Anthropic                struct {
		CachingMode string `yaml:"caching_mode"` // off|auto|system-only (default: auto)
		CacheTTL    string `yaml:"cache_ttl"`    // 5m|1h (default: 5m)
	} `yaml:"anthropic"`
	// Deprecated fields — kept for detection only, not wired to logic.
	// WARNING: Same YAML key names as Anthropic sub-struct fields.
	// Safe because Anthropic is behind yaml:"anthropic". Do NOT inline it.
	DeprecatedCachingMode   string `yaml:"caching_mode"`   // moved to anthropic.caching_mode
	DeprecatedCacheTTL      string `yaml:"cache_ttl"`      // moved to anthropic.cache_ttl
	DeprecatedPromptCaching *bool  `yaml:"prompt_caching"` // removed
	// ProviderOverrides allows per-provider region and endpoint overrides.
	// MaaS models (Mistral, DeepSeek, Qwen) have limited regional availability;
	// this lets each provider target the correct region independently.
	ProviderOverrides map[string]ProviderOverride `yaml:"provider_overrides"`
}

// getProviderOverride extracts region and endpoint from provider overrides.
// Returns the defaultRegion if no override is set or region is empty.
func getProviderOverride(overrides map[string]ProviderOverride, provider, defaultRegion string) (region, endpoint string) {
	region = defaultRegion
	if ov, ok := overrides[provider]; ok {
		if ov.Region != "" {
			region = ov.Region
		}
		endpoint = ov.Endpoint
	}
	return
}

// resolveAnthropicCatalogModel resolves an Anthropic catalog entry, suppressing any
// "global" catalog region override when strict residency is active on a non-global region.
func resolveAnthropicCatalogModel(
	ctx context.Context,
	store catalog.ModelCatalogStore,
	model, configuredRegion string,
	strictResidency bool,
) (string, string) {
	if store == nil {
		return "", ""
	}
	entry, err := store.Get(ctx, "anthropic", model)
	if err != nil || entry == nil {
		return "", ""
	}
	entryRegion := entry.Region
	if strictResidency && !strings.EqualFold(configuredRegion, "global") && strings.EqualFold(entryRegion, "global") {
		entryRegion = ""
	}
	return entry.ProviderModelID, entryRegion
}

// clampStrictResidency enforces strict_residency on a resolved provider region/endpoint
// when the configured base Vertex AI region is not "global".
func clampStrictResidency(providerName, baseRegion, provRegion, provEndpoint string, strict bool) (string, string) {
	if !strict || strings.EqualFold(baseRegion, "global") {
		return provRegion, provEndpoint
	}
	if strings.EqualFold(provRegion, "global") {
		slog.Warn("strict_residency: clamping provider region override from global to configured region",
			"provider", providerName, "clamped_to", baseRegion)
		provRegion = baseRegion
	}
	if provEndpoint != "" {
		if u, err := url.Parse(provEndpoint); err == nil && strings.EqualFold(u.Hostname(), "aiplatform.googleapis.com") {
			slog.Warn("strict_residency: ignoring global endpoint override",
				"provider", providerName, "clamped_to", baseRegion)
			provEndpoint = ""
		}
	}
	return provRegion, provEndpoint
}

// configureGeminiProviders configures "gemini-oai", "google", and "gemini-vertex"
// providers to route through Vertex AI using vertexCfg.Region (or provider_overrides)
// and ADC tokens.
func configureGeminiProviders(allProviders []proxy.Provider, vertexCfg VertexAIConfig, tokenSource oauth2.TokenSource) {
	projectID := vertexCfg.ProjectID
	if projectID == "" {
		return
	}
	baseRegion := vertexCfg.Region
	if baseRegion == "" {
		baseRegion = "us-central1"
	}

	for i, p := range allProviders {
		if p.Name != "gemini-oai" && p.Name != "google" && p.Name != "gemini-vertex" {
			continue
		}

		provRegion, provEndpoint := getProviderOverride(vertexCfg.ProviderOverrides, p.Name, baseRegion)
		provRegion, provEndpoint = clampStrictResidency(p.Name, baseRegion, provRegion, provEndpoint, vertexCfg.StrictResidency)

		if provEndpoint != "" {
			allProviders[i].UpstreamURL = provEndpoint
		} else {
			allProviders[i].UpstreamURL = proxy.VertexAIUpstreamURL(provRegion)
		}

		if p.Name == "gemini-oai" {
			allProviders[i].PathRewriter = &proxy.VertexAIGeminiOAIPathRewriter{
				ProjectID: projectID,
				Region:    provRegion,
			}
		} else {
			allProviders[i].PathRewriter = &proxy.VertexAIGooglePathRewriter{
				ProjectID: projectID,
				Region:    provRegion,
			}
		}

		if tokenSource != nil {
			allProviders[i].TokenSource = tokenSource
		}

		slog.Info("🔐 Gemini via Vertex AI configured",
			"provider", p.Name,
			"project", projectID,
			"region", provRegion,
			"endpoint_override", provEndpoint != "",
			"adc", tokenSource != nil)
	}
}

// configureMistralProvider routes Mistral through regional Vertex AI rawPredict
// while honoring strict_residency when vertexCfg.Region != "global".
func configureMistralProvider(allProviders []proxy.Provider, vertexCfg VertexAIConfig, tokenSource oauth2.TokenSource) {
	if vertexCfg.ProjectID == "" {
		return
	}
	baseRegion := vertexCfg.Region
	if baseRegion == "" {
		baseRegion = "us-central1"
	}
	mistralRegion, mistralEndpoint := getProviderOverride(vertexCfg.ProviderOverrides, "mistral", "us-central1")
	mistralRegion, mistralEndpoint = clampStrictResidency("mistral", baseRegion, mistralRegion, mistralEndpoint, vertexCfg.StrictResidency)

	for i, p := range allProviders {
		if p.Name != "mistral" {
			continue
		}
		if mistralEndpoint != "" {
			allProviders[i].UpstreamURL = mistralEndpoint
		} else {
			allProviders[i].UpstreamURL = proxy.VertexAIUpstreamURL(mistralRegion)
		}
		allProviders[i].PathRewriter = &proxy.VertexAIMaaSPathRewriter{
			ProjectID: vertexCfg.ProjectID,
			Region:    mistralRegion,
			Publisher: "mistralai",
		}
		if tokenSource != nil {
			allProviders[i].TokenSource = tokenSource
		}
		slog.Info("🔐 Mistral via Vertex AI configured",
			"provider", p.Name,
			"project", vertexCfg.ProjectID,
			"region", mistralRegion,
			"endpoint_override", mistralEndpoint != "",
			"adc", tokenSource != nil)
	}
}

// configureMaaSProviders routes Vertex AI MaaS providers (DeepSeek, Qwen, Z.AI, Meta, xAI)
// through regional OpenAI-compatible Vertex endpoints while honoring strict_residency.
func configureMaaSProviders(allProviders []proxy.Provider, vertexCfg VertexAIConfig, tokenSource oauth2.TokenSource) {
	if vertexCfg.ProjectID == "" {
		return
	}
	baseRegion := vertexCfg.Region
	if baseRegion == "" {
		baseRegion = "us-central1"
	}
	for i, p := range allProviders {
		defaultRegion, isMaaS := maaSProviderRegion[p.Name]
		if !isMaaS {
			continue
		}
		provRegion, provEndpoint := getProviderOverride(vertexCfg.ProviderOverrides, p.Name, defaultRegion)
		provRegion, provEndpoint = clampStrictResidency(p.Name, baseRegion, provRegion, provEndpoint, vertexCfg.StrictResidency)
		if provEndpoint != "" {
			allProviders[i].UpstreamURL = provEndpoint
		} else {
			allProviders[i].UpstreamURL = proxy.VertexAIUpstreamURL(provRegion)
		}
		allProviders[i].PathRewriter = &proxy.VertexAIGeminiOAIPathRewriter{
			ProjectID: vertexCfg.ProjectID,
			Region:    provRegion,
		}
		if tokenSource != nil {
			allProviders[i].TokenSource = tokenSource
		}
		slog.Info("🔐 "+p.Name+" via Vertex AI configured",
			"provider", p.Name,
			"project", vertexCfg.ProjectID,
			"region", provRegion,
			"endpoint_override", provEndpoint != "",
			"adc", tokenSource != nil)
	}
}

// buildCustomProviders converts ProviderConfig entries into proxy.Provider
// values, applying validation (skip empty name/upstream_url) and wiring
// AuthEnvVar / AuthHeader into the Provider's APIKey / AuthHeader fields.
// envLookup is typically os.Getenv but can be swapped for testing.
func buildCustomProviders(cfgs []ProviderConfig, envLookup func(string) string) []proxy.Provider {
	var out []proxy.Provider
	for _, cp := range cfgs {
		if cp.Enabled != nil && !*cp.Enabled {
			continue
		}
		if cp.Name == "" {
			slog.Warn("skipping custom provider with empty name")
			continue
		}
		if cp.UpstreamURL == "" {
			slog.Warn("skipping custom provider with empty upstream_url", "name", cp.Name)
			continue
		}
		p := proxy.Provider{
			Name:        cp.Name,
			UpstreamURL: cp.UpstreamURL,
		}
		if cp.AuthEnvVar != "" {
			if key := envLookup(cp.AuthEnvVar); key != "" {
				p.APIKey = key
				if cp.AuthHeader != "" {
					p.AuthHeader = cp.AuthHeader
				}
			}
		}
		out = append(out, p)
	}
	return out
}

func main() {
	// Set up structured logging to stderr.
	// LOG_LEVEL env var: DEBUG, INFO (default), WARN, ERROR (#704).
	logLevel := slog.LevelInfo
	if lvl := os.Getenv("LOG_LEVEL"); lvl != "" {
		switch strings.ToUpper(lvl) {
		case "DEBUG":
			logLevel = slog.LevelDebug
		case "INFO":
			logLevel = slog.LevelInfo
		case "WARN", "WARNING":
			logLevel = slog.LevelWarn
		case "ERROR":
			logLevel = slog.LevelError
		default:
			// Don't fail on unknown level — fall back to INFO and warn later.
			fmt.Fprintf(os.Stderr, "WARNING: unknown LOG_LEVEL %q, using INFO\n", lvl)
		}
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: logLevel,
	}))
	slog.SetDefault(logger)
	slog.Log(context.Background(), logLevel, "log level configured", "level", logLevel.String())

	cliFlags, err := parseCLIFlags(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		slog.Error("invalid CLI flags", "error", err)
		os.Exit(1)
	}

	cfg, err := loadConfigFromPath(cliFlags.configPath)
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}
	cliFlags.apply(cfg)
	logEffectiveConfig(cfg)
	// Check for deprecated config fields and warn the operator.
	if v := cfg.Proxy.VertexAI; v.DeprecatedCachingMode != "" || v.DeprecatedCacheTTL != "" || v.DeprecatedPromptCaching != nil {
		if v.DeprecatedCachingMode != "" {
			slog.Warn("⚠️  DEPRECATED CONFIG: proxy.vertex_ai.caching_mode has moved to proxy.vertex_ai.anthropic.caching_mode — update your config")
		}
		if v.DeprecatedCacheTTL != "" {
			slog.Warn("⚠️  DEPRECATED CONFIG: proxy.vertex_ai.cache_ttl has moved to proxy.vertex_ai.anthropic.cache_ttl — update your config")
		}
		if v.DeprecatedPromptCaching != nil {
			slog.Warn("⚠️  DEPRECATED CONFIG: proxy.vertex_ai.prompt_caching has been removed — use proxy.vertex_ai.anthropic.caching_mode instead")
		}
	}

	// Initialize OpenTelemetry SDK (metrics + tracing).
	otelShutdown, err := candelaotel.Setup(context.Background(), candelaotel.Config{
		ServiceName:    "candela-server",
		ServiceVersion: "0.11.4",
	})
	if err != nil {
		slog.Warn("failed to initialize otel", "error", err)
	} else {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = otelShutdown(shutdownCtx)
		}()
	}

	// Initialize storage backend with exponential backoff (#707).
	// Transient failures (e.g. BQ cold start, network blip) should not
	// crash the process — retry up to 3 times (delays: 1s, 2s) before giving up.
	var pgStore *pgstore.Store
	var reader storage.SpanReader
	var writers []storage.SpanWriter
	var closeFn func()
	{
		const maxAttempts = 3
		backoff := 1 * time.Second
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			var err error
			pgStore, reader, writers, closeFn, err = initStorageWithPG(cfg)
			if err == nil {
				break
			}
			// Clean up any partially initialized resources before retrying.
			if closeFn != nil {
				closeFn()
				closeFn = nil
			}
			pgStore = nil
			if attempt == maxAttempts {
				slog.Error("failed to initialize storage after retries", "error", err, "attempts", maxAttempts)
				os.Exit(1)
			}
			slog.Warn("storage initialization failed, retrying",
				"error", err, "attempt", attempt, "next_backoff", backoff)
			time.Sleep(backoff)
			backoff *= 2
		}
	}
	defer closeFn()
	slog.Info("storage initialized", "backend", cfg.Storage.Backend, "sinks", len(writers))

	// Initialize cost calculator.
	// Config backend relies on embedded pricing from New(); database-backed
	// catalogs (Firestore, Postgres) load pricing at runtime so start empty.
	var calc *costcalc.Calculator
	switch cfg.Catalog.Backend {
	case "firestore", "postgres":
		calc = costcalc.NewEmpty()
	default: // "config", "", or unrecognized (caught later)
		calc = costcalc.New()
	}
	if cfg.Pricing.DiscountPercent > 0 || len(cfg.Pricing.Models) > 0 {
		calc.LoadFromConfig(cfg.Pricing)
	}

	// Initialize model catalog store.
	var catalogStore catalog.ModelCatalogStore
	var catalogClosers []func()
	switch cfg.Catalog.Backend {
	case "firestore":
		collection := cfg.Catalog.Firestore.Collection
		if collection == "" {
			collection = "model_catalog"
		}
		projectID := cfg.Catalog.Firestore.ProjectID
		if projectID == "" {
			projectID = cfg.Firestore.ProjectID
		}
		databaseID := cfg.Catalog.Firestore.DatabaseID
		if databaseID == "" {
			databaseID = cfg.Firestore.DatabaseID
		}
		var fsClient *firestore.Client
		var err error
		if databaseID != "" && databaseID != "(default)" {
			fsClient, err = firestore.NewClientWithDatabase(context.Background(), projectID, databaseID)
		} else {
			fsClient, err = firestore.NewClient(context.Background(), projectID)
		}
		if err != nil {
			slog.Error("failed to create Firestore client for catalog", "error", err)
			slog.Warn("falling back to config-based catalog with embedded pricing")
			calc.LoadDefaults() // ensure embedded pricing is available for fallback
			catalogStore = catalog.NewConfigStore(nil)
		} else {
			catalogStore = catalog.NewFirestoreStore(fsClient, collection)
			catalogClosers = append(catalogClosers, func() { _ = fsClient.Close() })
		}
	case "postgres":
		if pgStore != nil && (cfg.Catalog.Postgres.DSN == "" || cfg.Catalog.Postgres.DSN == cfg.Storage.Postgres.DSN) {
			catalogStore = pgStore.CatalogStore()
		} else {
			dsn := cfg.Catalog.Postgres.DSN
			if dsn == "" {
				dsn = cfg.Storage.Postgres.DSN
			}
			catPG, err := openPostgresStore(context.Background(), dsn, cfg, false)
			if err != nil {
				slog.Error("failed to initialize Postgres client for catalog", "error", err)
				slog.Warn("falling back to config-based catalog with embedded pricing")
				calc.LoadDefaults()
				catalogStore = catalog.NewConfigStore(nil)
			} else {
				catalogStore = catPG.CatalogStore()
				catalogClosers = append(catalogClosers, func() { _ = catPG.Close() })
			}
		}
	case "config", "":
		catalogStore = catalog.NewConfigStore(nil) // uses Calculator's built-in defaults
	default:
		slog.Error("unknown catalog backend", "backend", cfg.Catalog.Backend)
		os.Exit(1)
	}
	defer func() {
		for _, fn := range catalogClosers {
			fn()
		}
	}()
	slog.Info("catalog store initialized", "backend", catalogStore.Source(), "writable", catalogStore.Writable())

	var lastSeedHash string
	if catalogStore.Writable() && cfg.Catalog.SeedFile != "" {
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 30*time.Second)
		h, n, attempted, err := syncCatalogSeedFile(seedCtx, catalogStore, cfg.Catalog.SeedFile, "")
		seedCancel()
		lastSeedHash = nextSeedHash(lastSeedHash, h, attempted, err)
		if err != nil {
			slog.Error("failed to seed catalog from file", "path", cfg.Catalog.SeedFile, "seeded", n, "error", err)
		} else {
			slog.Info("catalog seeded from file", "path", cfg.Catalog.SeedFile, "entries", n)
		}
	}

	// If the catalog is backed by a real store (not config), load entries into Calculator.
	var initialCatalogEntries []catalog.Entry
	if catalogStore.Source() != "config" {
		ctx := context.Background()
		entries, err := catalogStore.List(ctx, false) // only enabled models needed for pricing
		if err != nil {
			slog.Error("failed to load catalog entries", "error", err)
			calc.LoadDefaults() // fall back to embedded pricing
			slog.Warn("catalog unavailable, fell back to embedded pricing")
		} else {
			initialCatalogEntries = entries
			calc.LoadFromCatalog(entries)
		}
	}

	// Start the in-process span processor (fan-out to all writers).
	proc := processor.New(writers, calc, cfg.Worker.BatchSize)
	if reader != nil {
		detector := anomaly.New(reader, anomaly.DefaultConfig())
		proc.WithAnomalyDetector(detector)
		slog.Info("anomaly detector initialized", "window_days", 7, "sigma", 2.0)
	}
	go proc.Run(context.Background())
	defer proc.Stop()

	// Build the HTTP mux for ConnectRPC handlers.
	mux := http.NewServeMux()

	// Forward-declared variables populated later but captured by handler closures.
	var userStore storage.UserStore
	var shuttingDown atomic.Bool

	healthzHandler := newHealthzHandler()
	readyzHandler := newReadyzHandler(reader, func() storage.UserStore { return userStore }, &shuttingDown)
	mux.Handle("/healthz", healthzHandler)
	mux.Handle("/readyz", readyzHandler)

	// Catalog health check: returns backend, model count, latency, writable flag.
	// 503 when catalog is unhealthy (e.g. Firestore unavailable).
	mux.HandleFunc("/catalog/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if catalogStore == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(catalog.HealthStatus{Error: "catalog store is nil"})
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		status := catalog.CheckHealth(ctx, catalogStore)

		if !status.Healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(status)
	})

	var spendOB storage.SpendOutbox
	var llmProxy *proxy.Proxy
	var buildCompatModels func([]catalog.Entry) []proxy.CompatModel

	// Register ConnectRPC service handlers.

	// Initialize UserStore (Firestore, Postgres, or SQLite).
	// Needed by trace/dashboard handlers for user-scoped access control,
	// and by UserService for user management.
	userBackend := cfg.UserStore.Backend
	if env := os.Getenv("CANDELA_USER_BACKEND"); env != "" {
		userBackend = env
	}
	if userBackend == "" && !cfg.Firestore.Enabled && pgStore != nil {
		userBackend = "postgres"
	}

	if cfg.Firestore.Enabled || userBackend == "firestore" {
		fStore, err := firestorestore.New(context.Background(),
			cfg.Firestore.ProjectID, cfg.Firestore.DatabaseID)
		if err != nil {
			slog.Error("failed to initialize Firestore", "error", err)
			os.Exit(1)
		}

		// Apply budget timezone if configured (#136).
		if cfg.Budget.Timezone != "" {
			loc, err := time.LoadLocation(cfg.Budget.Timezone)
			if err != nil {
				slog.Error("invalid budget timezone", "timezone", cfg.Budget.Timezone, "error", err)
				os.Exit(1)
			}
			fStore.SetBudgetLocation(loc)
			slog.Info("budget timezone configured", "timezone", cfg.Budget.Timezone)
		}

		defer func() { _ = fStore.Close() }()
		userStore = fStore
	} else if userBackend == "postgres" {
		var uPG *pgstore.Store
		if pgStore != nil {
			uPG = pgStore
		} else {
			var err error
			uPG, err = openPostgresStore(context.Background(), cfg.Storage.Postgres.DSN, cfg, false)
			if err != nil {
				slog.Error("failed to initialize Postgres user store", "error", err)
				os.Exit(1)
			}
			pgStore = uPG
			defer func() { _ = uPG.Close() }()
		}
		if cfg.Budget.Timezone != "" {
			loc, err := time.LoadLocation(cfg.Budget.Timezone)
			if err != nil {
				slog.Error("invalid budget timezone", "timezone", cfg.Budget.Timezone, "error", err)
				os.Exit(1)
			}
			uPG.SetBudgetLocation(loc)
			slog.Info("budget timezone configured", "timezone", cfg.Budget.Timezone)
		}
		userStore = uPG
		slog.Info("Postgres UserStore initialized")
	} else if userBackend == "sqlite" {
		userDbPath := cfg.UserStore.Path
		if userDbPath == "" {
			if cfg.Storage.SQLite.Path != "" {
				userDbPath = cfg.Storage.SQLite.Path
			} else {
				userDbPath = "candela-users.db"
			}
		}
		sqStore, err := sqlitestore.NewUserStore(userDbPath)
		if err != nil {
			slog.Error("failed to initialize SQLite user store", "error", err, "path", userDbPath)
			os.Exit(1)
		}
		if cfg.Budget.Timezone != "" {
			loc, err := time.LoadLocation(cfg.Budget.Timezone)
			if err != nil {
				slog.Error("invalid budget timezone", "timezone", cfg.Budget.Timezone, "error", err)
				os.Exit(1)
			}
			sqStore.SetBudgetLocation(loc)
			slog.Info("budget timezone configured", "timezone", cfg.Budget.Timezone)
		}
		defer func() { _ = sqStore.Close() }()
		userStore = sqStore
		slog.Info("SQLite UserStore initialized", "path", userDbPath)
	}

	if pgStore != nil {
		pgCleanupCtx, pgCleanupCancel := context.WithCancel(context.Background())
		var pgCleanupWG sync.WaitGroup
		pgCleanupWG.Add(1)
		go func() {
			defer pgCleanupWG.Done()
			ticker := time.NewTicker(15 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-pgCleanupCtx.Done():
					return
				case <-ticker.C:
					runCtx, runCancel := context.WithTimeout(pgCleanupCtx, 30*time.Second)
					if n, err := pgStore.DeleteExpiredSessions(runCtx); err != nil {
						slog.Warn("postgres: expired session cleanup failed", "error", err)
					} else if n > 0 {
						slog.Debug("postgres: cleaned expired sessions", "deleted", n)
					}
					if n, err := pgStore.CleanupExpiredRateLimits(runCtx); err != nil {
						slog.Warn("postgres: expired rate limit cleanup failed", "error", err)
					} else if n > 0 {
						slog.Debug("postgres: cleaned expired rate limits", "deleted", n)
					}
					if n, err := pgStore.DeleteExpiredCLITokens(runCtx); err != nil {
						slog.Warn("postgres: expired cli token cleanup failed", "error", err)
					} else if n > 0 {
						slog.Debug("postgres: cleaned expired cli tokens", "deleted", n)
					}
					if n, err := pgStore.DeleteExpiredCLIAuthCodes(runCtx); err != nil {
						slog.Warn("postgres: expired cli auth code cleanup failed", "error", err)
					} else if n > 0 {
						slog.Debug("postgres: cleaned expired cli auth codes", "deleted", n)
					}
					runCancel()
				}
			}
		}()
		defer func() {
			pgCleanupCancel()
			pgCleanupWG.Wait()
		}()
	}

	if userStore != nil {
		// Create protovalidate interceptor (validates request fields before handler).
		validateInterceptor := validate.NewInterceptor()

		// Audit interceptor logs all mutation RPCs with actor identity and outcome.
		auditLogger := audit.NewSlogLogger()
		auditInterceptor := audit.Interceptor(auditLogger, audit.DefaultMutationProcedures)

		userPath, userH := candelav1connect.NewUserServiceHandler(
			connecthandlers.NewUserHandler(userStore, cfg.Users.DefaultDailyBudgetUSD),
			connect.WithInterceptors(validateInterceptor, auth.AdminInterceptor(userStore), auditInterceptor))
		mux.Handle(userPath, userH)
		slog.Info("UserService registered", "path", userPath,
			"admin_guard", true, "validation", true, "audit", true,
			"default_daily_budget", cfg.Users.DefaultDailyBudgetUSD)
	} else {
		slog.Info("UserStore disabled — UserService not available, all users see all traces")
	}

	tracePath, traceH := candelav1connect.NewTraceServiceHandler(
		connecthandlers.NewTraceHandler(reader, userStore))
	mux.Handle(tracePath, traceH)

	ingestionPath, ingestionH := candelav1connect.NewIngestionServiceHandler(
		connecthandlers.NewIngestionHandlerDirect(proc))
	mux.Handle(ingestionPath, ingestionH)

	dashboardPath, dashboardH := candelav1connect.NewDashboardServiceHandler(
		connecthandlers.NewDashboardHandler(reader, userStore))
	mux.Handle(dashboardPath, dashboardH)

	// Initialize project store (Postgres when active, otherwise SQLite).
	var projectStore storage.ProjectStore
	projectBackend := cfg.ProjectStore.Backend
	if projectBackend == "" && pgStore != nil {
		projectBackend = "postgres"
	}
	switch projectBackend {
	case "postgres":
		if pgStore == nil {
			slog.Error("project_store.backend=postgres requires storage.postgres.dsn")
			os.Exit(1)
		}
		projectStore = pgStore
		slog.Info("Postgres ProjectStore initialized")
	case "", "sqlite":
		projPath := cfg.ProjectStore.Path
		if projPath == "" {
			projPath = "candela-projects.db"
		}
		pStore, err := projectdb.New(projPath)
		if err != nil {
			slog.Error("failed to initialize project store", "error", err)
			os.Exit(1)
		}
		defer func() { _ = pStore.Close() }()
		projectStore = pStore
	default:
		slog.Error("unknown project_store backend", "backend", projectBackend)
		os.Exit(1)
	}

	// Build audit interceptor for services outside the Firestore block.
	// If Firestore is disabled, auditInterceptor is nil-safe (not wired).
	var projectInterceptors, catalogInterceptors []connect.Interceptor
	catalogValidateInterceptor := validate.NewInterceptor()
	if userStore != nil {
		auditLogger := audit.NewSlogLogger()
		auditInterceptor := audit.Interceptor(auditLogger, audit.DefaultMutationProcedures)
		projectInterceptors = []connect.Interceptor{auditInterceptor}
		catalogInterceptors = []connect.Interceptor{catalogValidateInterceptor, auditInterceptor}
	} else {
		catalogInterceptors = []connect.Interceptor{catalogValidateInterceptor}
	}

	projectPath, projectH := candelav1connect.NewProjectServiceHandler(
		connecthandlers.NewProjectHandler(projectStore, userStore),
		connect.WithInterceptors(projectInterceptors...))
	mux.Handle(projectPath, projectH)

	catalogPath, catalogH := candelav1connect.NewModelCatalogServiceHandler(
		connecthandlers.NewCatalogHandler(catalogStore, userStore),
		connect.WithInterceptors(catalogInterceptors...))
	mux.Handle(catalogPath, catalogH)

	slog.Info("ConnectRPC services registered",
		"trace", tracePath,
		"ingestion", ingestionPath,
		"dashboard", dashboardPath,
		"project", projectPath,
		"catalog", catalogPath)

	// ── Task Spend & Task Budgets API ──────────────────────────────────
	var spendCache *taskspend.Cache
	if userStore != nil {
		spendCache = taskspend.New(userStore, taskspend.DefaultTTL)
		// NOTE: StartEvictor deferred to after signal.NotifyContext (#782).
		mux.HandleFunc("/api/v1/task-spend/", taskspend.Handler(spendCache, userStore))
		slog.Info("task spend API registered", "path", "/api/v1/task-spend/{taskID}")

		taskBudgetSAAllowlist := auth.NewServiceAccountAllowlist(cfg.Auth.TaskBudgetAllowedServiceAccounts)
		tbHandler := taskbudgets.Handler(userStore, userStore, taskBudgetSAAllowlist, spendCache)
		mux.HandleFunc("/api/v1/task-budgets", tbHandler)
		mux.HandleFunc("/api/v1/task-budgets/", tbHandler)
		slog.Info("task budgets API registered",
			"paths", []string{"/api/v1/task-budgets", "/api/v1/task-budgets/{taskID}"},
			"allowlisted_sas", taskBudgetSAAllowlist.Len())

		// ── Model Limits API (#721) + Budget Forecast API (#719) ──────
		mlHandler := modellimits.Handler(userStore, userStore)
		fcHandler := forecast.Handler(userStore, userStore)
		mux.HandleFunc("/api/v1/users/", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/budget-forecast") {
				fcHandler.ServeHTTP(w, r)
				return
			}
			mlHandler.ServeHTTP(w, r)
		})
		slog.Info("model limits API registered", "path", "/api/v1/users/{userID}/model-limits")
		slog.Info("budget forecast API registered", "path", "/api/v1/users/{userID}/budget-forecast")
	} else {
		slog.Warn("task spend API disabled: no user store configured")
	}

	mux.HandleFunc("/api/v1/leaderboard/tenants", leaderboard.Handler(reader, userStore))
	slog.Info("tenant leaderboard API registered", "path", "/api/v1/leaderboard/tenants")

	// Register LLM proxy routes (selective activation).
	if cfg.Proxy.Enabled {
		allProviders := proxy.DefaultProviders()

		// Remove disabled providers (from config YAML).
		if len(cfg.DisabledProviders) > 0 {
			disabled := make(map[string]bool, len(cfg.DisabledProviders))
			for _, name := range cfg.DisabledProviders {
				disabled[strings.ToLower(name)] = true
			}
			filtered := allProviders[:0]
			for _, p := range allProviders {
				if !disabled[strings.ToLower(p.Name)] {
					filtered = append(filtered, p)
				}
			}
			allProviders = filtered
			slog.Info("disabled providers from config", "count", len(cfg.DisabledProviders), "names", cfg.DisabledProviders)
		}

		// Add custom providers (from config YAML).
		customProviders := buildCustomProviders(cfg.CustomProviders, os.Getenv)
		for _, p := range customProviders {
			slog.Info("added custom provider", "name", p.Name, "upstream", p.UpstreamURL,
				"has_api_key", p.APIKey != "", "auth_header", p.AuthHeader)
		}
		allProviders = append(allProviders, customProviders...)

		// Get ADC token source for automatic GCP auth.
		// Used by Anthropic (Vertex AI), Gemini, and Google providers so the
		// Cloud Run service account authenticates to upstream APIs on behalf
		// of users — individual user tokens never reach the upstream provider.
		tokenSource, adcErr := google.DefaultTokenSource(context.Background(),
			"https://www.googleapis.com/auth/cloud-platform")
		if adcErr != nil {
			slog.Warn("failed to get GCP ADC — GCP-backed providers will require manual auth",
				"error", adcErr)
		}

		// Gemini/Google and Anthropic providers route through the configured Vertex AI
		// region (cfg.Proxy.VertexAI.Region) and authenticate via ADC OAuth2 tokens.

		// Attach FormatTranslator + PathRewriter + ADC to Anthropic providers
		// when Vertex AI is configured. Anthropic routes through Vertex AI publisher
		// endpoints (rawPredict/streamRawPredict).
		if cfg.Proxy.VertexAI.ProjectID != "" {
			region := cfg.Proxy.VertexAI.Region // guaranteed non-empty by loadConfig()

			for i, p := range allProviders {
				switch p.Name {
				case "anthropic", "anthropic-vertex":
					allProviders[i].UpstreamURL = proxy.VertexAIUpstreamURL(region)
					allProviders[i].PathRewriter = &proxy.VertexAIPathRewriter{
						ProjectID: cfg.Proxy.VertexAI.ProjectID,
						Region:    region,
						ModelResolver: func(model string) (string, string) {
							return resolveAnthropicCatalogModel(context.Background(), catalogStore, model, region, cfg.Proxy.VertexAI.StrictResidency)
						},
					}
					if tokenSource != nil {
						allProviders[i].TokenSource = tokenSource
					}
					// Only add format translation for the OpenAI-compat "anthropic" provider.
					// anthropic-vertex is a native Messages API passthrough (for Claude Code).
					if p.Name == "anthropic" {
						ft := &proxy.AnthropicFormatTranslator{}
						// Fall back to deprecated top-level fields if new sub-struct fields are empty.
						cachingMode := cfg.Proxy.VertexAI.Anthropic.CachingMode
						if cachingMode == "" && cfg.Proxy.VertexAI.DeprecatedCachingMode != "" {
							cachingMode = cfg.Proxy.VertexAI.DeprecatedCachingMode
						}
						if cachingMode != "" {
							ft.SetCachingMode(proxy.ParseCachingMode(cachingMode))
						}

						cacheTTL := cfg.Proxy.VertexAI.Anthropic.CacheTTL
						if cacheTTL == "" && cfg.Proxy.VertexAI.DeprecatedCacheTTL != "" {
							cacheTTL = cfg.Proxy.VertexAI.DeprecatedCacheTTL
						}
						if cacheTTL != "" {
							ft.SetCacheTTL(proxy.ParseCacheTTL(cacheTTL))
						}
						allProviders[i].FormatTranslator = ft
					}
					slog.Info("🔐 Anthropic via Vertex AI configured",
						"provider", p.Name,
						"project", cfg.Proxy.VertexAI.ProjectID,
						"region", region,
						"adc", tokenSource != nil,
						"format_translation", p.Name == "anthropic",
						"caching_mode", cfg.Proxy.VertexAI.Anthropic.CachingMode)
				}
			}
		}

		// Configure Gemini providers — route through the configured Vertex AI
		// region (or provider_overrides) with ADC OAuth2 tokens.
		// Requires a ProjectID for the endpoint path.
		geminiProjectID := cfg.Proxy.VertexAI.ProjectID
		if geminiProjectID != "" {
			configureGeminiProviders(allProviders, cfg.Proxy.VertexAI, tokenSource)
		} else {
			// Without a project ID, Vertex AI providers can't route.
			// Remove them from allProviders to prevent broken defaults.
			slog.Warn("⚠️ Vertex AI providers require vertex_ai.project_id — Vertex AI providers will be disabled")
			var filtered []proxy.Provider
			for _, p := range allProviders {
				if vertexAIProviders[p.Name] {
					// Skip — these need Vertex AI project ID
					continue
				}
				filtered = append(filtered, p)
			}
			allProviders = filtered
		}

		// Configure Mistral and Vertex MaaS providers with strict_residency enforcement.
		if cfg.Proxy.VertexAI.ProjectID != "" {
			configureMistralProvider(allProviders, cfg.Proxy.VertexAI, tokenSource)
			configureMaaSProviders(allProviders, cfg.Proxy.VertexAI, tokenSource)
		}

		// Validate provider_overrides keys — warn on unknown providers.
		if len(cfg.Proxy.VertexAI.ProviderOverrides) > 0 {
			for name := range cfg.Proxy.VertexAI.ProviderOverrides {
				if !vertexAIProviders[name] {
					slog.Warn("⚠️ unknown provider in provider_overrides — will be ignored",
						"provider", name)
				}
			}
		}

		var activeProviders []proxy.Provider

		if len(cfg.Proxy.Providers) > 0 {
			// Filter to only the configured providers.
			enabled := make(map[string]bool)
			for _, name := range cfg.Proxy.Providers {
				enabled[name] = true
			}
			for _, p := range allProviders {
				if enabled[p.Name] {
					activeProviders = append(activeProviders, p)
				}
			}
		} else {
			// No filter — enable all providers.
			activeProviders = allProviders
		}

		if len(activeProviders) > 0 {
			flexPayGoAllowlist := auth.NewServiceAccountAllowlist(cfg.Proxy.VertexAI.FlexPayGoServiceAccounts)
			proxyMetrics, pmErr := candelaotel.NewProxyMetrics(otel.GetMeterProvider())
			if pmErr != nil {
				slog.Warn("failed to initialize proxy metrics", "error", pmErr)
			}
			llmProxy, err = proxy.New(proxy.Config{
				Providers:           activeProviders,
				ProjectID:           cfg.Proxy.ProjectID,
				MaxRequestCost:      cfg.Proxy.MaxRequestCost,
				DailyLimits:         cfg.Proxy.DailyLimits,
				Policy:              cfg.Proxy.Policy,
				Catalog:             catalogStore,
				MaxIdleConns:        cfg.Proxy.MaxIdleConns,
				MaxIdleConnsPerHost: cfg.Proxy.MaxIdleConnsPerHost,
				MaxConnsPerHost:     cfg.Proxy.MaxConnsPerHost,
				MaxContentLen:       cfg.Proxy.MaxContentLen,
				IncludeContent:      cfg.Proxy.IncludeContent,
				StrictSABudget:      cfg.ServiceAccounts.StrictBudget,
				MaxRequestBodyBytes: cfg.Proxy.MaxRequestBodyBytes,
				PassthroughHeaders:  cfg.Proxy.PassthroughHeaders,
				Metrics:             proxyMetrics,
			}, proc, calc, proxy.WithFlexPayGoPolicy(flexPayGoAllowlist, cfg.Proxy.VertexAI.FlexPayGoAllowGlobal))
			if err != nil {
				slog.Error("invalid proxy configuration", "error", err)
				os.Exit(1)
			}

			// Wire team-mode features if UserStore is available.
			if userStore != nil {
				llmProxy.SetUserStore(userStore)
				channels := []storage.Notifier{&notify.LogNotifier{}}
				if cfg.Notifications.SlackWebhookURL != "" {
					channels = append(channels, notify.NewSlackNotifier(cfg.Notifications.SlackWebhookURL))
					slog.Info("🔔 Slack budget alerts enabled")
				}
				if cfg.Notifications.Webhook.Enabled {
					wh := notify.NewWebhookNotifier(cfg.Notifications.Webhook)
					channels = append(channels, wh)
					slog.Info("🔔 Webhook budget alerts enabled",
						"endpoint", wh.RedactedEndpoint())
				}
				llmProxy.SetBudgetChecker(notify.NewBudgetChecker(channels...))

				// Wire durable spend outbox: prefer Postgres outbox when Postgres is active,
				// otherwise use local SQLite outbox.
				if pgStore != nil {
					ob := pgStore.SpendOutbox()
					spendOB = ob
					llmProxy.SetSpendOutbox(ob)
					spendWorker := spendoutbox.NewSpendSyncWorker(ob, userStore, 10*time.Second)
					spendWorker.Start()
					defer spendWorker.Stop()
					slog.Info("💾 Postgres spend outbox + retry worker enabled")
				} else {
					obDir := ""
					if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
						obDir = filepath.Join(home, ".candela")
					} else {
						obDir = "/etc/candela" // Created and chown'd in Dockerfile
					}
					obPath := filepath.Join(obDir, "spend-outbox.db")
					obErr := os.MkdirAll(filepath.Dir(obPath), 0o700)
					if obErr != nil && obDir != "/etc/candela" {
						slog.Warn("failed to create spend outbox in home dir, falling back to /etc/candela",
							"path", filepath.Dir(obPath), "error", obErr)
						obDir = "/etc/candela"
						obPath = filepath.Join(obDir, "spend-outbox.db")
						obErr = os.MkdirAll(filepath.Dir(obPath), 0o700)
					}
					if obErr != nil {
						slog.Warn("spend outbox disabled: failed to create directory", "path", filepath.Dir(obPath), "error", obErr)
					} else {
						ob, obErr := spendoutbox.New(obPath)
						if obErr != nil {
							slog.Warn("spend outbox unavailable — failed DeductSpend calls will not be retried",
								"error", obErr)
						} else {
							spendOB = ob
							llmProxy.SetSpendOutbox(ob)
							// Start background retry worker.
							spendWorker := spendoutbox.NewSpendSyncWorker(ob, userStore, 10*time.Second)
							spendWorker.Start()
							// IMPORTANT: defer order is LIFO — close DB AFTER stopping worker.
							defer func() { _ = ob.Close() }()
							defer spendWorker.Stop()
							slog.Info("💾 Spend outbox + retry worker enabled", "path", obPath)
						}
					}
				}

				slog.Info("🔔 Budget deduction + notifications wired into proxy")

				// #608: Wire SA default budget for auto-provisioning.
				if cfg.ServiceAccounts.DefaultDailyBudgetUSD > 0 {
					llmProxy.SetSADefaultBudget(cfg.ServiceAccounts.DefaultDailyBudgetUSD)
					if len(cfg.Auth.AllowedServiceAccounts) > 0 {
						slog.Warn("⚠️  SA budget enforcement active — service accounts without a configured budget "+
							"will be auto-provisioned at the default daily limit. "+
							"Use SetBudget RPC or CANDELA_SA_DAILY_BUDGET_USD to adjust.",
							"default_daily_usd", cfg.ServiceAccounts.DefaultDailyBudgetUSD,
							"allowed_sa_count", len(cfg.Auth.AllowedServiceAccounts))
					}
				}
			}

			llmProxy.RegisterRoutes(mux)

			// Build set of active provider names for quick lookup.
			activeSet := make(map[string]bool, len(activeProviders))
			for _, p := range activeProviders {
				activeSet[p.Name] = true
			}

			// Deduplicate models: the pricing table may have both short names
			// (e.g. "claude-sonnet-4") and dated variants ("claude-sonnet-4-20250514")
			// that resolve to the same underlying model. Keep all of them — the
			// compat layer's prefix-based alias resolution handles short→long mapping.
			buildCompatModels = func(entries []catalog.Entry) []proxy.CompatModel {
				providerModelIDs := make(map[string]string, len(entries))
				for _, e := range entries {
					if e.ProviderModelID != "" && e.ProviderModelID != e.ModelID {
						providerModelIDs[e.Provider+"/"+e.ModelID] = e.ProviderModelID
					}
				}

				seen := make(map[string]bool)
				var models []proxy.CompatModel
				for _, m := range calc.Models() {
					compatProvider, ok := pricingToCompat[m.Provider]
					if !ok || !activeSet[compatProvider] {
						continue
					}
					key := compatProvider + "/" + m.Model
					if seen[key] {
						continue
					}
					seen[key] = true
					cm := proxy.CompatModel{
						ID:       m.Model,
						Provider: compatProvider,
					}
					if pmid := providerModelIDs[m.Provider+"/"+m.Model]; pmid != "" {
						cm.Aliases = []string{pmid}
					}
					models = append(models, cm)
				}

				// Append models explicitly configured in proxy.lmstudio.models (#708).
				for _, lm := range cfg.Proxy.LMStudio.Models {
					if len(activeProviders) > 0 && !activeSet[lm.Provider] {
						continue
					}
					key := lm.Provider + "/" + lm.ID
					if seen[key] {
						continue
					}
					seen[key] = true
					models = append(models, lm)
				}

				// Append custom provider models so they survive catalog refreshes.
				for _, cp := range cfg.CustomProviders {
					if cp.Enabled != nil && !*cp.Enabled {
						continue
					}
					if !activeSet[cp.Name] {
						continue
					}
					for _, modelID := range cp.Models {
						models = append(models, proxy.CompatModel{
							ID:       modelID,
							Provider: cp.Name,
						})
					}
				}

				return models
			}

			compatModels := buildCompatModels(initialCatalogEntries)

			if len(compatModels) > 0 || cfg.Catalog.Backend == "postgres" || cfg.Catalog.Backend == "firestore" {
				llmProxy.RegisterCompatRoutes(mux, compatModels)
				slog.Info("📋 /v1/models endpoint registered", "models", len(compatModels))
			}

			var names []string
			for _, p := range activeProviders {
				names = append(names, "/proxy/"+p.Name+"/")
			}
			slog.Info("🔀 LLM proxy enabled", "routes", names)

		} else {
			slog.Warn("proxy enabled but no valid providers configured")
		}
	}

	// Periodic catalog refresh & seed-file reconciliation: when backed by
	// any non-config store (e.g. Firestore or Postgres), reload the catalog
	// every 60s regardless of whether the LLM proxy is enabled so ingestion
	// Calculator pricing and declarative seed files stay synchronized.
	if catalogStore != nil && catalogStore.Source() != "config" {
		catalogDone := make(chan struct{})
		go func() {
			ticker := time.NewTicker(60 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					lastSeedHash = reconcileAndRefreshCatalog(
						context.Background(),
						catalogStore,
						cfg.Catalog.SeedFile,
						lastSeedHash,
						func(entries []catalog.Entry) {
							calc.LoadFromCatalog(entries)
							if llmProxy != nil && buildCompatModels != nil {
								llmProxy.RefreshModels(buildCompatModels(entries))
							}
						},
					)
				case <-catalogDone:
					return
				}
			}
		}()
		// Ensure the goroutine is stopped when the server exits.
		defer close(catalogDone)
		slog.Info("🔄 catalog refresh goroutine started", "interval", "60s")
	}

	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
	// Wrap the mux with Firebase Auth middleware.
	devMode := cfg.Auth.DevMode
	// Cloud Run service URL is the audience for Google ID tokens (candela-local).
	cloudRunURL := os.Getenv("CLOUD_RUN_URL")

	// Guard: never allow dev mode on Cloud Run. Fail-closed.
	if err := validateAuthConfig(devMode, os.Getenv("K_SERVICE"), cloudRunURL); err != nil {
		slog.Error("FATAL: " + err.Error())
		os.Exit(1)
	}

	// Initialize Firebase Admin SDK for token verification only when needed:
	// legacy path (no resolvers and no BFF enabled) or explicit "firebase" resolver.
	needsFirebase := len(cfg.Auth.Resolvers) == 0 && !cfg.Auth.BFF.Enabled
	for _, r := range cfg.Auth.Resolvers {
		if r.Type == "firebase" {
			needsFirebase = true
			break
		}
	}
	var tokenVerifier auth.TokenVerifier
	if !devMode && needsFirebase {
		fbApp, err := firebase.NewApp(context.Background(), nil)
		if err != nil {
			slog.Error("failed to initialize Firebase Admin SDK", "error", err)
			os.Exit(1)
		}
		fbAuthClient, err := fbApp.Auth(context.Background())
		if err != nil {
			slog.Error("failed to get Firebase Auth client", "error", err)
			os.Exit(1)
		}
		tokenVerifier = auth.NewFirebaseTokenVerifier(fbAuthClient)
		slog.Info("🔐 Firebase Auth initialized")
	}

	// Build a UserAuthorizer from the Firestore UserStore (if available).
	// This restricts access to only registered users.
	var userAuth auth.UserAuthorizer
	if userStore != nil {
		userAuth = func(ctx context.Context, email string) error {
			rec, err := userStore.GetUserByEmail(ctx, email)
			if err != nil {
				// Distinguish "not found" from transient errors so the
				// middleware can return 403 vs 500 appropriately.
				if errors.Is(err, storage.ErrNotFound) {
					return fmt.Errorf("%w: %s", auth.ErrNotRegistered, email)
				}
				return err // transient — will trigger 500
			}
			if rec != nil && rec.Status == storage.StatusInactive {
				return &auth.ForbiddenError{Message: "user account is inactive"}
			}
			return nil
		}
	}

	saAllowlist := auth.NewServiceAccountAllowlist(cfg.Auth.AllowedServiceAccounts)

	// HIGH-5: Debug metrics endpoint (JSON, no Prometheus dependency).
	// Requires admin role — exposes dropped span counts and spend data (#625, #706).
	mux.Handle("/debug/metrics", newMetricsHandler(MetricsDeps{
		UserStore: userStore,
		DevMode:   cfg.Auth.DevMode,
		LLMProxy:  llmProxy,
		SpendOB:   spendOB,
		Processor: proc,
	}))

	provisionCfg := auth.ProvisionConfig{
		AutoProvisionUsers:        cfg.Auth.AutoProvisionUsers,
		DefaultUserDailyBudgetUSD: cfg.Auth.DefaultUserDailyBudgetUSD,
		AdminRoleClaim:            cfg.Auth.AdminRoleClaim,
		AdminRoleValue:            cfg.Auth.AdminRoleValue,
	}
	if provisionCfg.DefaultUserDailyBudgetUSD == 0 && cfg.Users.DefaultDailyBudgetUSD > 0 {
		provisionCfg.DefaultUserDailyBudgetUSD = cfg.Users.DefaultDailyBudgetUSD
	}

	var sessionStore storage.SessionStore
	var cliTokenStore storage.CLITokenStore
	if pgStore != nil {
		sessionStore = pgStore
		cliTokenStore = pgStore
	}
	if cfg.Auth.BFF.Enabled {
		if len(cfg.Auth.BFF.AllowedOrigins) == 0 && len(cfg.CORS.AllowedOrigins) > 0 {
			cfg.Auth.BFF.AllowedOrigins = cfg.CORS.AllowedOrigins
		}
		bffHandler, bffErr := auth.NewBFFHandler(context.Background(), cfg.Auth.BFF, provisionCfg, sessionStore, userStore)
		if bffErr != nil {
			slog.Error("FATAL: failed to initialize OIDC BFF handler", "error", bffErr)
			os.Exit(1)
		}
		bffHandler.RegisterRoutes(mux)
		if cliTokenStore != nil {
			cliTokenTTL := time.Duration(cfg.Auth.CLITokenTTLDays) * 24 * time.Hour
			bffHandler.SetCLITokenStore(cliTokenStore, cliTokenTTL)
			bffHandler.RegisterCLITokenRoutes(mux)
			slog.Info("🔐 BFF CLI token routes registered",
				"paths", []string{"/auth/cli-login", "/auth/cli-token", "/api/v1/cli-tokens"},
				"default_ttl_days", cfg.Auth.CLITokenTTLDays)
		}
		slog.Info("🔐 OIDC BFF auth routes registered",
			"issuer", cfg.Auth.BFF.Issuer,
			"cookie_name", bffHandler.CookieName(),
			"auto_provision", provisionCfg.AutoProvisionUsers)
	} else {
		mux.HandleFunc("/auth/me", auth.NewDisabledAuthMeHandler(devMode))
	}

	var authedMux http.Handler
	if len(cfg.Auth.Resolvers) > 0 || cfg.Auth.BFF.Enabled {
		var chain *auth.ResolverChain
		if len(cfg.Auth.Resolvers) > 0 {
			var err error
			chain, err = auth.BuildResolverChain(context.Background(), cfg.Auth.Resolvers, auth.BuildOptions{
				FirebaseVerifier: tokenVerifier,
				CloudRunAudience: cloudRunURL,
				SAAllowlist:      saAllowlist,
				DevMode:          devMode,
			})
			if err != nil {
				slog.Error("FATAL: failed to build auth resolver chain", "error", err)
				os.Exit(1)
			}
			slog.Info("🔐 Config-driven resolver chain active", "resolver_count", len(cfg.Auth.Resolvers))
		}
		allowedOrigins := cfg.Auth.BFF.AllowedOrigins
		if len(allowedOrigins) == 0 {
			allowedOrigins = cfg.CORS.AllowedOrigins
		}
		authedMux = auth.ChainAuthMiddlewareWithOptions(mux, auth.ChainMiddlewareOptions{
			Chain:          chain,
			UserAuth:       userAuth,
			UserStore:      userStore,
			SAAllowlist:    saAllowlist,
			SessionStore:   sessionStore,
			CLITokenStore:  cliTokenStore,
			CookieName:     cfg.Auth.BFF.CookieName,
			AllowedOrigins: allowedOrigins,
			Provision:      provisionCfg,
			BFFEnabled:     cfg.Auth.BFF.Enabled,
			DevMode:        devMode,
		})
	} else {
		// Legacy path: hardcoded Firebase → Google OIDC → Google OAuth chain.
		authedMux = auth.FirebaseAuthMiddleware(
			mux,
			tokenVerifier,
			cloudRunURL,
			userAuth,
			devMode,
			cfg.Auth.AllowedServiceAccounts,
		)
	}
	if devMode {
		slog.Warn("⚠️  ===================================================================== ⚠️")
		slog.Warn("⚠️  CRITICAL SECURITY WARNING: AUTHENTICATION IS DISABLED (dev_mode=true) ⚠️")
		slog.Warn("⚠️  Synthetic admin identity (dev-admin) will be injected for all calls.  ⚠️")
		slog.Warn("⚠️  DO NOT USE IN PRODUCTION OR ANY EXPOSED/INTERNET-FACING NETWORK.     ⚠️")
		slog.Warn("⚠️  ===================================================================== ⚠️")
	}

	// Enable both HTTP/1 and unencrypted HTTP/2 (replaces deprecated h2c package).
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	// #640: Wrap authedMux with corsMiddleware on the outside so that
	// auth error responses (401/403) and preflight OPTIONS retain CORS headers.
	handler := corsMiddleware(authedMux, cfg.CORS.AllowedOrigins)

	srv := &http.Server{
		Addr:              addr,
		Handler:           candelaotel.HTTPMiddleware(handler),
		Protocols:         &protocols,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      60 * time.Minute, // generous for long-running streaming LLM responses (Enterprise Gateway 60m requirement)
		IdleTimeout:       120 * time.Second,
	}

	// Graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Start the task spend cache evictor now that we have the signal context (#782).
	if spendCache != nil {
		spendCache.StartEvictor(ctx, 30*time.Second)
	}

	errCh := make(chan error, 2)
	var adminSrv *http.Server
	if cfg.Server.AdminAddr != "" {
		adminSrv = &http.Server{
			Addr:              cfg.Server.AdminAddr,
			Handler:           newAdminMux(promhttp.Handler(), healthzHandler, readyzHandler),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		go func() {
			slog.Info("📊 Candela admin/metrics server starting", "addr", cfg.Server.AdminAddr)
			if err := adminSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("admin server: %w", err)
			}
		}()
	}

	go func() {
		slog.Info("🕯️ Candela server starting", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		slog.Error("server failed to start", "error", err)
		stop()
	case <-ctx.Done():
	}
	stop() // Restore default signal handling — a second Ctrl+C force-quits.
	slog.Info("shutting down...")

	// Flip readiness BEFORE calling Shutdown so LBs stop sending traffic.
	shuttingDown.Store(true)
	slog.Info("readyz now returns 503 — draining for 5s")
	time.Sleep(5 * time.Second)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown error", "error", err)
	}
	if adminSrv != nil {
		if err := adminSrv.Shutdown(shutdownCtx); err != nil {
			slog.Error("admin server shutdown error", "error", err)
		}
	}
	slog.Info("server stopped")
}

func newHealthzHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, `{"status": "ok"}`)
	})
}

func newReadyzHandler(reader storage.SpanReader, getUserStore func() storage.UserStore, shuttingDown *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if shuttingDown != nil && shuttingDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintln(w, `{"status": "shutting_down"}`)
			return
		}
		if reader != nil {
			if err := reader.Ping(r.Context()); err != nil {
				slog.Error("readyz: storage ping failed", "error", err)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprintln(w, `{"status": "not_ready", "reason": "storage_unavailable"}`)
				return
			}
		}
		if getUserStore != nil {
			if p, ok := getUserStore().(interface{ Ping(context.Context) error }); ok {
				if err := p.Ping(r.Context()); err != nil {
					slog.Error("readyz: user store ping failed", "error", err)
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = fmt.Fprintln(w, `{"status": "not_ready", "reason": "user_store_unavailable"}`)
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, `{"status": "ready"}`)
	})
}

func newAdminMux(promHandler, healthz, readyz http.Handler) *http.ServeMux {
	adminMux := http.NewServeMux()
	adminMux.Handle("/metrics", promHandler)
	adminMux.Handle("/healthz", healthz)
	adminMux.Handle("/readyz", readyz)
	return adminMux
}

func openPostgresStore(ctx context.Context, dsn string, cfg *Config, requireDorisSync bool) (*pgstore.Store, error) {
	if dsn == "" {
		dsn = cfg.Storage.Postgres.DSN
	}
	var cacheTTL time.Duration
	if cfg.Storage.Postgres.UserCacheTTL != "" {
		d, err := time.ParseDuration(cfg.Storage.Postgres.UserCacheTTL)
		if err != nil {
			return nil, fmt.Errorf("invalid storage.postgres.user_cache_ttl: %w", err)
		}
		cacheTTL = d
	}
	return pgstore.New(ctx, pgstore.Config{
		DSN:                        dsn,
		MaxConns:                   cfg.Storage.Postgres.MaxConns,
		MinConns:                   cfg.Storage.Postgres.MinConns,
		RetentionDays:              cfg.Storage.Postgres.RetentionDays,
		UserCacheTTL:               cacheTTL,
		IncludeContent:             cfg.Storage.Postgres.IncludeContent || cfg.Proxy.IncludeContent,
		DisablePartitions:          cfg.Storage.Postgres.DisablePartitions,
		RequireDorisSyncBeforeDrop: requireDorisSync,
	})
}

func parseOptionalDuration(raw, field string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", field, err)
	}
	return d, nil
}

func newDorisWriterFromConfig(cfg DorisConfig) (*dorisstore.Writer, error) {
	flushInterval, err := parseOptionalDuration(cfg.FlushInterval, "storage.doris.flush_interval")
	if err != nil {
		return nil, err
	}
	reqTimeout, err := parseOptionalDuration(cfg.RequestTimeout, "storage.doris.request_timeout")
	if err != nil {
		return nil, err
	}
	return dorisstore.NewWriter(dorisstore.WriterConfig{
		FEURL:                cfg.FEURL,
		Database:             cfg.Database,
		Table:                cfg.Table,
		Username:             cfg.Username,
		Password:             cfg.Password,
		AllowedBEHostPattern: cfg.AllowedBEHostPattern,
		FlushInterval:        flushInterval,
		FlushRows:            cfg.FlushRows,
		FlushBytes:           cfg.FlushBytes,
		GroupCommit:          cfg.GroupCommit,
		RequestTimeout:       reqTimeout,
	})
}

func newDorisReaderFromConfig(cfg DorisConfig) (*dorisstore.Reader, error) {
	if cfg.ReaderDSN == "" {
		return nil, nil
	}
	return dorisstore.NewReader(dorisstore.ReaderConfig{
		DSN:          cfg.ReaderDSN,
		Database:     cfg.Database,
		Table:        cfg.Table,
		MaxOpenConns: cfg.MaxOpenConns,
		MaxIdleConns: cfg.MaxIdleConns,
	})
}

func initStorageWithPG(cfg *Config) (*pgstore.Store, storage.SpanReader, []storage.SpanWriter, func(), error) {
	var pgStore *pgstore.Store
	var reader storage.SpanReader
	var writers []storage.SpanWriter
	var closers []func()

	cleanupOnErr := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}

	switch cfg.Storage.Backend {
	case "duckdb":
		store, err := duckdbstore.New(duckdbstore.Config{
			Path: cfg.Storage.DuckDB.Path,
		})
		if err != nil {
			return nil, nil, nil, nil, err
		}
		reader = store
		writers = append(writers, store)
		closers = append(closers, func() { _ = store.Close() })
	case "sqlite":
		store, err := sqlitestore.New(sqlitestore.Config{
			Path: cfg.Storage.SQLite.Path,
		})
		if err != nil {
			return nil, nil, nil, nil, err
		}
		reader = store
		writers = append(writers, store)
		closers = append(closers, func() { _ = store.Close() })
	case "bigquery":
		store, err := bqstore.New(context.Background(), bqstore.Config{
			ProjectID: cfg.Storage.BigQuery.ProjectID,
			Dataset:   cfg.Storage.BigQuery.Dataset,
			Table:     cfg.Storage.BigQuery.Table,
			Location:  cfg.Storage.BigQuery.Location,
		})
		if err != nil {
			return nil, nil, nil, nil, err
		}
		reader = store
		writers = append(writers, store)
		closers = append(closers, func() { _ = store.Close() })
	case "postgres":
		store, err := openPostgresStore(context.Background(), cfg.Storage.Postgres.DSN, cfg, false)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		pgStore = store
		reader = store
		writers = append(writers, store)
		closers = append(closers, func() { _ = store.Close() })
	case "doris":
		dw, err := newDorisWriterFromConfig(cfg.Storage.Doris)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		closers = append(closers, func() { _ = dw.Close() })
		dr, err := newDorisReaderFromConfig(cfg.Storage.Doris)
		if err != nil {
			cleanupOnErr()
			return nil, nil, nil, nil, err
		}
		if dr == nil {
			cleanupOnErr()
			return nil, nil, nil, nil, fmt.Errorf("storage.doris.reader_dsn is required for doris backend")
		}
		closers = append(closers, func() { _ = dr.Close() })
		reader = dr
		writers = append(writers, dw)
	case "tiered":
		store, err := openPostgresStore(context.Background(), cfg.Storage.Postgres.DSN, cfg, cfg.Storage.Doris.FEURL != "")
		if err != nil {
			return nil, nil, nil, nil, err
		}
		pgStore = store
		closers = append(closers, func() { _ = store.Close() })

		var dw *dorisstore.Writer
		if cfg.Storage.Doris.FEURL != "" {
			dw, err = newDorisWriterFromConfig(cfg.Storage.Doris)
			if err != nil {
				cleanupOnErr()
				return nil, nil, nil, nil, err
			}
			closers = append(closers, func() { _ = dw.Close() })
		}

		dr, err := newDorisReaderFromConfig(cfg.Storage.Doris)
		if err != nil {
			cleanupOnErr()
			return nil, nil, nil, nil, err
		}
		if dr != nil {
			closers = append(closers, func() { _ = dr.Close() })
		}

		var coldReader storage.SpanReader
		if dr != nil {
			coldReader = dr
		}
		var coldWriter storage.SpanWriter
		if dw != nil {
			coldWriter = dw
		}
		tStore, err := tieredstore.New(tieredstore.Config{
			Hot:           store,
			ColdReader:    coldReader,
			ColdWriter:    coldWriter,
			HotWindowDays: cfg.Storage.Doris.HotWindowDays,
		})
		if err != nil {
			cleanupOnErr()
			return nil, nil, nil, nil, err
		}
		reader = tStore
		writers = append(writers, tStore)
		closers = append(closers, func() { _ = tStore.Close() })

		if dw != nil {
			backfillInterval, err := parseOptionalDuration(cfg.Storage.Doris.BackfillInterval, "storage.doris.backfill_interval")
			if err != nil {
				cleanupOnErr()
				return nil, nil, nil, nil, err
			}
			bfCfg := cfg.Storage.Doris
			bfCfg.GroupCommit = "sync_mode"
			bfDW, err := newDorisWriterFromConfig(bfCfg)
			if err != nil {
				cleanupOnErr()
				return nil, nil, nil, nil, err
			}
			closers = append(closers, func() { _ = bfDW.Close() })

			bf := dorisstore.NewBackfillWorker(store, bfDW, dorisstore.BackfillConfig{
				PollInterval: backfillInterval,
				BatchSize:    cfg.Storage.Doris.BackfillBatchSize,
			})
			bf.Start()
			// Registered after tStore.Close() and bfDW.Close() so LIFO stops backfill first.
			closers = append(closers, bf.Stop)
		}
	default:
		return nil, nil, nil, nil, fmt.Errorf("unknown storage backend: %s", cfg.Storage.Backend)
	}

	// Append optional OTLP export sink.
	if cfg.Sinks.OTLP.Enabled {
		otlpW, err := otlpexporter.New(context.Background(), otlpexporter.Config{
			Endpoint:       cfg.Sinks.OTLP.Endpoint,
			Protocol:       cfg.Sinks.OTLP.Protocol,
			Headers:        cfg.Sinks.OTLP.Headers,
			Insecure:       cfg.Sinks.OTLP.Insecure,
			Compression:    cfg.Sinks.OTLP.Compression,
			TimeoutSec:     cfg.Sinks.OTLP.TimeoutSec,
			IncludeContent: cfg.Sinks.OTLP.IncludeContent,
		})
		if err != nil {
			if cfg.Sinks.OTLP.Required {
				cleanupOnErr()
				return nil, nil, nil, nil, fmt.Errorf("otlp exporter required but failed to initialize: %w", err)
			}
			slog.Error("failed to initialize OTLP exporter (non-fatal)", "error", err)
		} else {
			writers = append(writers, otlpW)
			closers = append(closers, func() { _ = otlpW.Close() })
			slog.Info("📡 OTLP export sink added to fan-out")
		}
	}

	closeFn := func() {
		// Reverse order: close workers/sinks/tiered before primary Postgres pool.
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}

	return pgStore, reader, writers, closeFn, nil
}

// parseConfig parses configuration from raw YAML bytes, rejecting unknown fields (#708),
// and applies defaults and environment variable overrides.
func parseConfig(data []byte) (*Config, error) {
	var cfg Config
	cfg.ServiceAccounts.DefaultDailyBudgetUSD = 10.0 // #608: default before YAML so explicit 0 disables

	if len(data) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parsing config: %w", err)
		}
		var extra any
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			if err == nil {
				return nil, fmt.Errorf("parsing config: multiple YAML documents not supported")
			}
			return nil, fmt.Errorf("parsing config trailing document: %w", err)
		}
	}

	if cfg.Server.Port == 0 || cfg.Server.Port == 8181 {
		if env := os.Getenv("PORT"); env != "" {
			if val, err := strconv.Atoi(env); err == nil && val > 0 {
				cfg.Server.Port = val
			}
		}
	}
	if cfg.Server.Port == 0 {
		cfg.Server.Port = 8181
	}
	if env := os.Getenv("CANDELA_ADMIN_ADDR"); env != "" {
		cfg.Server.AdminAddr = env
	} else if cfg.Server.AdminAddr == "" {
		if env := strings.TrimSpace(os.Getenv("ADMIN_PORT")); env != "" {
			if strings.Contains(env, ":") {
				cfg.Server.AdminAddr = env
			} else {
				cfg.Server.AdminAddr = ":" + env
			}
		}
	}
	if env := os.Getenv("CANDELA_STORAGE_BACKEND"); env != "" {
		cfg.Storage.Backend = env
	}
	if cfg.Storage.Backend == "" {
		cfg.Storage.Backend = "duckdb"
	}
	if cfg.Storage.SQLite.Path == "" && cfg.Storage.SQLite.DSN != "" {
		cfg.Storage.SQLite.Path = cfg.Storage.SQLite.DSN
	}

	// Postgres storage & pool env overrides (fall back to standard DATABASE_URL).
	if env := os.Getenv("CANDELA_POSTGRES_DSN"); env != "" {
		cfg.Storage.Postgres.DSN = env
	} else if cfg.Storage.Postgres.DSN == "" {
		if env := os.Getenv("DATABASE_URL"); env != "" {
			cfg.Storage.Postgres.DSN = env
		}
	}
	if env := os.Getenv("CANDELA_POSTGRES_MAX_CONNS"); env != "" {
		if val, err := strconv.ParseInt(env, 10, 32); err == nil && val > 0 {
			cfg.Storage.Postgres.MaxConns = int32(val)
		}
	}
	if env := os.Getenv("CANDELA_POSTGRES_RETENTION_DAYS"); env != "" {
		if val, err := strconv.Atoi(env); err == nil && val > 0 {
			cfg.Storage.Postgres.RetentionDays = val
		}
	}

	// Doris env overrides (including mounted password files & host/user split env).
	if env := os.Getenv("CANDELA_DORIS_FE_URL"); env != "" {
		cfg.Storage.Doris.FEURL = env
	}
	if env := os.Getenv("CANDELA_DORIS_READER_DSN"); env != "" {
		cfg.Storage.Doris.ReaderDSN = env
	}
	if env := os.Getenv("CANDELA_DORIS_DATABASE"); env != "" {
		cfg.Storage.Doris.Database = env
	}
	if env := os.Getenv("CANDELA_DORIS_TABLE"); env != "" {
		cfg.Storage.Doris.Table = env
	}
	if env := os.Getenv("CANDELA_DORIS_USERNAME"); env != "" {
		cfg.Storage.Doris.Username = env
	}
	if env := os.Getenv("CANDELA_DORIS_PASSWORD"); env != "" {
		cfg.Storage.Doris.Password = env
	} else if cfg.Storage.Doris.Password == "" {
		if passFile := os.Getenv("CANDELA_DORIS_PASSWORD_FILE"); passFile != "" {
			secret, err := readSecretFileTrimmed(passFile)
			if err != nil {
				return nil, fmt.Errorf("reading CANDELA_DORIS_PASSWORD_FILE: %w", err)
			}
			cfg.Storage.Doris.Password = secret
		}
	}
	if cfg.Storage.Doris.ReaderDSN == "" {
		if readerHost := strings.TrimSpace(os.Getenv("CANDELA_DORIS_READER_HOST")); readerHost != "" {
			readerUser := strings.TrimSpace(os.Getenv("CANDELA_DORIS_READER_USER"))
			if readerUser == "" {
				readerUser = cfg.Storage.Doris.Username
			}
			readerPass := os.Getenv("CANDELA_DORIS_READER_PASSWORD")
			if readerPass == "" {
				if passFile := os.Getenv("CANDELA_DORIS_READER_PASSWORD_FILE"); passFile != "" {
					secret, err := readSecretFileTrimmed(passFile)
					if err != nil {
						return nil, fmt.Errorf("reading CANDELA_DORIS_READER_PASSWORD_FILE: %w", err)
					}
					readerPass = secret
				}
			}
			if readerPass == "" {
				readerPass = cfg.Storage.Doris.Password
			}
			dbName := cfg.Storage.Doris.Database
			if dbName == "" {
				dbName = "candela"
			}
			hostPort := readerHost
			if !strings.Contains(hostPort, ":") {
				hostPort += ":9030"
			}
			mysqlCfg := mysql.NewConfig()
			mysqlCfg.User = readerUser
			mysqlCfg.Passwd = readerPass
			mysqlCfg.Net = "tcp"
			mysqlCfg.Addr = hostPort
			mysqlCfg.DBName = dbName
			mysqlCfg.ParseTime = true
			cfg.Storage.Doris.ReaderDSN = mysqlCfg.FormatDSN()
		}
	}
	if env := os.Getenv("CANDELA_DORIS_ALLOWED_BE_HOST_PATTERN"); env != "" {
		cfg.Storage.Doris.AllowedBEHostPattern = env
	}
	if env := strings.TrimSpace(os.Getenv("CANDELA_DORIS_GROUP_COMMIT")); env != "" {
		cfg.Storage.Doris.GroupCommit = env
	}
	if env := os.Getenv("CANDELA_DORIS_HOT_WINDOW_DAYS"); env != "" {
		if val, err := strconv.Atoi(env); err == nil && val > 0 {
			cfg.Storage.Doris.HotWindowDays = val
		}
	}

	// Catalog backend: env var override, then default to "config".
	if env := os.Getenv("CANDELA_CATALOG_BACKEND"); env != "" {
		cfg.Catalog.Backend = env
	}
	if cfg.Catalog.Backend == "" {
		cfg.Catalog.Backend = "config"
	}
	if env := strings.TrimSpace(os.Getenv("CANDELA_CATALOG_SEED_FILE")); env != "" {
		cfg.Catalog.SeedFile = env
	}
	if cfg.Catalog.Backend == "postgres" && cfg.Catalog.Postgres.DSN == "" {
		cfg.Catalog.Postgres.DSN = cfg.Storage.Postgres.DSN
	}

	// Budget timezone: env var override (no default — empty means UTC).
	if env := os.Getenv("CANDELA_BUDGET_TIMEZONE"); env != "" {
		cfg.Budget.Timezone = env
	}

	// Vertex AI region: env var override, then default to "us-central1".
	// We default to us-central1 (not "global") because regional MaaS
	// providers like Mistral are NOT available on the global endpoint.
	if env := os.Getenv("CANDELA_VERTEX_REGION"); env != "" {
		cfg.Proxy.VertexAI.Region = env
	}
	if cfg.Proxy.VertexAI.Region == "" {
		cfg.Proxy.VertexAI.Region = "us-central1"
	}
	if env := os.Getenv("CANDELA_VERTEX_STRICT_RESIDENCY"); env != "" {
		if val, err := strconv.ParseBool(env); err == nil {
			cfg.Proxy.VertexAI.StrictResidency = val
		}
	}
	if env := os.Getenv("CANDELA_FLEX_PAYGO_SERVICE_ACCOUNTS"); env != "" {
		cfg.Proxy.VertexAI.FlexPayGoServiceAccounts = append(cfg.Proxy.VertexAI.FlexPayGoServiceAccounts, splitCommaTrimmed(env)...)
	}
	if env := os.Getenv("CANDELA_FLEX_PAYGO_ALLOW_GLOBAL"); env != "" {
		if val, err := strconv.ParseBool(env); err == nil {
			cfg.Proxy.VertexAI.FlexPayGoAllowGlobal = val
		}
	}

	// Auth: allowed service accounts — env var override (comma-separated).
	// This lets Terraform / Cloud Run inject SAs without a config.yaml mount.
	if env := os.Getenv("CANDELA_ALLOWED_SERVICE_ACCOUNTS"); env != "" {
		cfg.Auth.AllowedServiceAccounts = append(cfg.Auth.AllowedServiceAccounts, splitCommaTrimmed(env)...)
	}
	if env := os.Getenv("CANDELA_TASK_BUDGET_ALLOWED_SERVICE_ACCOUNTS"); env != "" {
		cfg.Auth.TaskBudgetAllowedServiceAccounts = append(cfg.Auth.TaskBudgetAllowedServiceAccounts, splitCommaTrimmed(env)...)
	}

	// Proxy hardening overrides — env vars for containerized / Cloud Run deployments.
	if env := os.Getenv("CANDELA_MAX_REQUEST_BODY_BYTES"); env != "" {
		if val, err := strconv.ParseInt(env, 10, 64); err == nil && val > 0 {
			cfg.Proxy.MaxRequestBodyBytes = val
		}
	}
	if env := os.Getenv("CANDELA_PASSTHROUGH_HEADERS"); env != "" {
		cfg.Proxy.PassthroughHeaders = append(cfg.Proxy.PassthroughHeaders, splitCommaTrimmed(env)...)
	}

	// Service account default daily budget & strict fail-closed flag.
	// Default $10/day is set before YAML unmarshal; explicit YAML 0 or env 0 disables.
	if env := os.Getenv("CANDELA_SA_DAILY_BUDGET_USD"); env != "" {
		if val, err := strconv.ParseFloat(env, 64); err == nil && val >= 0 {
			cfg.ServiceAccounts.DefaultDailyBudgetUSD = val
		}
	}
	if env := os.Getenv("CANDELA_STRICT_SA_BUDGET"); env != "" {
		if val, err := strconv.ParseBool(env); err == nil {
			cfg.ServiceAccounts.StrictBudget = val
		}
	}
	if env := os.Getenv("CANDELA_PROXY_INCLUDE_CONTENT"); env != "" {
		if val, err := strconv.ParseBool(env); err == nil {
			cfg.Proxy.IncludeContent = val
		}
	}
	if env := os.Getenv("CANDELA_OTLP_INCLUDE_CONTENT"); env != "" {
		if val, err := strconv.ParseBool(env); err == nil {
			cfg.Sinks.OTLP.IncludeContent = val
		}
	}

	// Auth: dev mode, auto-provisioning, and BFF OIDC env overrides.
	if env := os.Getenv("CANDELA_DEV_MODE"); env != "" {
		if val, err := strconv.ParseBool(env); err == nil {
			cfg.Auth.DevMode = val
		}
	}
	if env := os.Getenv("CANDELA_AUTO_PROVISION_USERS"); env != "" {
		if val, err := strconv.ParseBool(env); err == nil {
			cfg.Auth.AutoProvisionUsers = val
		}
	}
	if env := os.Getenv("CANDELA_DEFAULT_USER_DAILY_BUDGET_USD"); env != "" {
		if val, err := strconv.ParseFloat(env, 64); err == nil && val >= 0 {
			cfg.Auth.DefaultUserDailyBudgetUSD = val
		}
	}
	if env := os.Getenv("CANDELA_ADMIN_ROLE_CLAIM"); env != "" {
		cfg.Auth.AdminRoleClaim = env
	}
	if env := os.Getenv("CANDELA_ADMIN_ROLE_VALUE"); env != "" {
		cfg.Auth.AdminRoleValue = env
	}
	if env := os.Getenv("CANDELA_CLI_TOKEN_TTL_DAYS"); env != "" {
		if val, err := strconv.Atoi(env); err == nil && val > 0 {
			if val > 90 {
				val = 90
			}
			cfg.Auth.CLITokenTTLDays = val
		}
	}
	if cfg.Auth.CLITokenTTLDays <= 0 {
		cfg.Auth.CLITokenTTLDays = 30
	} else if cfg.Auth.CLITokenTTLDays > 90 {
		cfg.Auth.CLITokenTTLDays = 90
	}
	cfg.Auth.BFF.ApplyEnvOverrides()
	applyResolverEnvOverrides(&cfg)

	return &cfg, nil
}

func readSecretFileTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func applyResolverEnvOverrides(cfg *Config) {
	oidcIssuer := strings.TrimSpace(os.Getenv("CANDELA_OIDC_ISSUER"))
	oidcAudience := strings.TrimSpace(os.Getenv("CANDELA_OIDC_AUDIENCE"))
	if oidcIssuer != "" || oidcAudience != "" {
		if cfg.Auth.BFF.Enabled && cfg.Auth.BFF.Issuer == "" && oidcIssuer != "" {
			cfg.Auth.BFF.Issuer = oidcIssuer
		}
		found := false
		for i := range cfg.Auth.Resolvers {
			if cfg.Auth.Resolvers[i].Type == "oidc" {
				found = true
				if oidcIssuer != "" {
					cfg.Auth.Resolvers[i].Issuer = oidcIssuer
				}
				if oidcAudience != "" {
					cfg.Auth.Resolvers[i].Audience = oidcAudience
				}
			}
		}
		if !found && oidcIssuer != "" && oidcAudience != "" {
			cfg.Auth.Resolvers = append(cfg.Auth.Resolvers, auth.ResolverEntry{
				Type:     "oidc",
				Issuer:   oidcIssuer,
				Audience: oidcAudience,
			})
		}
	}

	if googleAud := strings.TrimSpace(os.Getenv("CANDELA_GOOGLE_OIDC_AUDIENCE")); googleAud != "" {
		found := false
		for i := range cfg.Auth.Resolvers {
			if cfg.Auth.Resolvers[i].Type == "google_oidc" {
				found = true
				cfg.Auth.Resolvers[i].Audience = googleAud
			}
		}
		if !found {
			cfg.Auth.Resolvers = append(cfg.Auth.Resolvers, auth.ResolverEntry{
				Type:     "google_oidc",
				Audience: googleAud,
			})
		}
	}
}

type cliFlags struct {
	configPath string
	backend    string
	adminAddr  string
}

func (f cliFlags) apply(cfg *Config) {
	if f.backend != "" {
		cfg.Storage.Backend = f.backend
	}
	if f.adminAddr != "" {
		cfg.Server.AdminAddr = f.adminAddr
	}
}

func parseCLIFlags(args []string) (cliFlags, error) {
	var f cliFlags
	fs := flag.NewFlagSet("candela-server", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.configPath, "config", "", "Path to Candela YAML config file")
	fs.StringVar(&f.backend, "backend", "", "Storage backend (duckdb, sqlite, bigquery, postgres, doris, tiered)")
	fs.StringVar(&f.adminAddr, "admin-addr", "", "Admin/metrics HTTP listen address (e.g. :9090)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(os.Stderr)
			fs.Usage()
		}
		return cliFlags{}, err
	}
	return f, nil
}

// applyCLIFlags parses supported CLI flags (--config, --backend, --admin-addr) and applies
// any explicitly provided values over config/environment defaults.
func applyCLIFlags(cfg *Config, args []string) error {
	f, err := parseCLIFlags(args)
	if err != nil {
		return err
	}
	f.apply(cfg)
	return nil
}

func splitCommaTrimmed(raw string) []string {
	var out []string
	for _, s := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func loadConfig() (*Config, error) {
	return loadConfigFromPath("")
}

func loadConfigFromPath(explicitPath string) (*Config, error) {
	cfgPath := explicitPath
	if cfgPath == "" {
		cfgPath = os.Getenv("CANDELA_CONFIG")
	}
	if cfgPath == "" {
		cfgPath = "config.yaml"
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && explicitPath == "" {
			// No config file — use defaults (DuckDB, port 8181).
			slog.Warn("config file not found, using defaults", "path", cfgPath)
			return parseConfig(nil)
		}
		return nil, fmt.Errorf("reading config %s: %w", cfgPath, err)
	}

	return parseConfig(data)
}

// logEffectiveConfig logs non-sensitive startup configuration parameters,
// masking secrets and sensitive endpoints to prevent log credential leaks (#708).
func logEffectiveConfig(cfg *Config) {
	slackStatus := "[NOT CONFIGURED]"
	if cfg.Notifications.SlackWebhookURL != "" {
		slackStatus = "[CONFIGURED]"
	}

	webhookSecretStatus := "[NOT CONFIGURED]"
	if cfg.Notifications.Webhook.Secret != "" {
		webhookSecretStatus = "[REDACTED]"
	}

	authMode := "production"
	if cfg.Auth.DevMode {
		authMode = "dev_mode (unauthenticated)"
	}

	otlpHeadersConfigured := len(cfg.Sinks.OTLP.Headers) > 0

	slog.Info("⚙️  effective configuration",
		"server.host", cfg.Server.Host,
		"server.port", cfg.Server.Port,
		"server.admin_addr", cfg.Server.AdminAddr,
		"storage.backend", cfg.Storage.Backend,
		"proxy.enabled", cfg.Proxy.Enabled,
		"proxy.include_content", cfg.Proxy.IncludeContent,
		"proxy.project_id", cfg.Proxy.ProjectID,
		"proxy.vertex_ai.region", cfg.Proxy.VertexAI.Region,
		"proxy.vertex_ai.strict_residency", cfg.Proxy.VertexAI.StrictResidency,
		"proxy.vertex_ai.flex_paygo_allow_global", cfg.Proxy.VertexAI.FlexPayGoAllowGlobal,
		"proxy.vertex_ai.flex_paygo_sas", len(cfg.Proxy.VertexAI.FlexPayGoServiceAccounts),
		"service_accounts.strict_budget", cfg.ServiceAccounts.StrictBudget,
		"catalog.backend", cfg.Catalog.Backend,
		"catalog.seed_file", cfg.Catalog.SeedFile,
		"auth.mode", authMode,
		"auth.bff_enabled", cfg.Auth.BFF.Enabled,
		"auth.auto_provision_users", cfg.Auth.AutoProvisionUsers,
		"auth.task_budget_allowed_sas", len(cfg.Auth.TaskBudgetAllowedServiceAccounts),
		"budget.timezone", cfg.Budget.Timezone,
		"cors.allowed_origins", cfg.CORS.AllowedOrigins,
		"notifications.slack", slackStatus,
		"notifications.webhook_enabled", cfg.Notifications.Webhook.Enabled,
		"notifications.webhook_secret", webhookSecretStatus,
		"sinks.otlp_enabled", cfg.Sinks.OTLP.Enabled,
		"sinks.otlp_include_content", cfg.Sinks.OTLP.IncludeContent,
		"sinks.otlp_headers_configured", otlpHeadersConfigured,
	)
}

// corsMiddleware wraps an http.Handler with CORS headers.
// Origins are configurable; defaults to localhost dev servers if none specified.
func corsMiddleware(next http.Handler, origins []string) http.Handler {
	// Build allowed set. Default to localhost dev servers.
	if len(origins) == 0 {
		origins = []string{"http://localhost:3000", "http://localhost:8080"}
	}
	allowed := make(map[string]bool, len(origins))
	allowAll := false
	for _, o := range origins {
		if o == "*" {
			allowAll = true
			slog.Warn("⚠️  CORS configured with wildcard '*' origin — all origins permitted; specify explicit origins in production (cors.allowed_origins)")
		}
		allowed[o] = true
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")

		if allowed[origin] && origin != "*" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Add("Vary", "Origin")
		} else if allowAll {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}

		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, Connect-Protocol-Version, Connect-Timeout-Ms, Traceparent, Tracestate, X-Request-ID, X-Session-Id, X-Candela-Tenant-Id, X-Candela-Job-Id")
		w.Header().Set("Access-Control-Expose-Headers", "Connect-Content-Encoding, X-Trace-Id")
		w.Header().Set("Access-Control-Max-Age", "86400")

		// Handle preflight.
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// MetricsDeps provides the runtime dependencies for /debug/metrics (#625, #706).
type MetricsDeps struct {
	UserStore storage.UserStore
	DevMode   bool
	LLMProxy  *proxy.Proxy
	SpendOB   storage.SpendOutbox
	Processor *processor.SpanProcessor
}

// newMetricsHandler creates the HTTP handler for the /debug/metrics endpoint (#625, #706).
// Requires admin role — exposes dropped span counts and spend data.
// Fails closed: if userStore is nil and not in dev mode, denies access entirely.
func newMetricsHandler(deps MetricsDeps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Admin-only guard: look up caller role from userStore.
		// Fail closed: if userStore is nil (Firestore disabled) and not in
		// dev mode, deny access entirely (#706, CWE-862).
		if deps.UserStore == nil {
			if !deps.DevMode {
				http.Error(w, "admin access required (user store not configured)", http.StatusForbidden)
				return
			}
		} else {
			caller := auth.FromContext(r.Context())
			if caller == nil {
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
			record, err := deps.UserStore.GetUser(r.Context(), caller.ID)
			if err != nil {
				if !errors.Is(err, storage.ErrNotFound) {
					slog.Error("metrics authorization lookup failed", "error", err)
					http.Error(w, "authorization lookup failed", http.StatusInternalServerError)
					return
				}
				http.Error(w, "admin access required", http.StatusForbidden)
				return
			}
			if record == nil || record.Role != storage.RoleAdmin {
				http.Error(w, "admin access required", http.StatusForbidden)
				return
			}
		}
		type sinkMetric struct {
			Name          string `json:"name"`
			State         string `json:"state"`
			TotalWrites   int64  `json:"total_writes"`
			TotalFailures int64  `json:"total_failures"`
			TotalDropped  int64  `json:"total_dropped"`
		}
		type metrics struct {
			Proxy struct {
				DroppedSpans       int64   `json:"dropped_spans"`
				SASpendUSD         float64 `json:"sa_spend_usd"`
				SpendOutboxPending int64   `json:"spend_outbox_pending"`
			} `json:"proxy"`
			Processor struct {
				DroppedSpans int64        `json:"dropped_spans"`
				Sinks        []sinkMetric `json:"sinks"`
			} `json:"processor"`
		}
		var m metrics
		if deps.LLMProxy != nil {
			m.Proxy.DroppedSpans = deps.LLMProxy.DroppedSpans()
			m.Proxy.SASpendUSD = float64(deps.LLMProxy.SASpendMicroUSD()) / 1_000_000
		}
		if deps.SpendOB != nil {
			if pending, err := deps.SpendOB.Pending(r.Context()); err == nil {
				m.Proxy.SpendOutboxPending = pending
			}
		}
		if deps.Processor != nil {
			m.Processor.DroppedSpans = deps.Processor.DroppedSpans()
			for _, sh := range deps.Processor.SinkHealth() {
				m.Processor.Sinks = append(m.Processor.Sinks, sinkMetric{
					Name:          sh.Name,
					State:         sh.State,
					TotalWrites:   sh.TotalWrites,
					TotalFailures: sh.TotalFailures,
					TotalDropped:  sh.TotalDropped,
				})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(m)
	})
}

var onGCECheck = metadata.OnGCE

// validateAuthConfig checks that the auth configuration is safe for the runtime environment.
// Returns an error if the configuration would be insecure.
func validateAuthConfig(devMode bool, kService, cloudRunURL string) error {
	if devMode {
		// Detect production environments beyond Cloud Run (#648, #580).
		// Any of these env vars indicate the server is running in a managed
		// production environment where dev_mode must not be enabled.
		prodIndicators := []struct {
			env  string
			desc string
		}{
			{"K_SERVICE", "Cloud Run"},
			{"K_REVISION", "Cloud Run / Knative"},
			{"KUBERNETES_SERVICE_HOST", "Kubernetes"},
			{"ECS_CONTAINER_METADATA_URI", "AWS ECS"},
			{"ECS_CONTAINER_METADATA_URI_V4", "AWS ECS v4"},
			{"AWS_LAMBDA_FUNCTION_NAME", "AWS Lambda"},
			{"CONTAINER_APP_NAME", "Azure Container Apps"},
			{"GAE_ENV", "App Engine"},
			{"GAE_INSTANCE", "App Engine"},
		}
		for _, p := range prodIndicators {
			if v := os.Getenv(p.env); v != "" {
				return fmt.Errorf("auth.dev_mode=true is not allowed in %s (%s=%s)", p.desc, p.env, v)
			}
		}

		if onGCECheck != nil && onGCECheck() {
			return fmt.Errorf("auth.dev_mode=true is not allowed on Google Cloud Platform (GCE metadata server detected)")
		}
	}
	if kService != "" && cloudRunURL == "" {
		slog.Warn("CLOUD_RUN_URL not set on Cloud Run — Google ID token validation (Strategy 2) will be skipped; tokens will fall through to OAuth2 userinfo (slower)")
	}
	return nil
}
