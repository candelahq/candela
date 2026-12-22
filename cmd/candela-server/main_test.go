package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/candelahq/candela/pkg/auth"
	candelaotel "github.com/candelahq/candela/pkg/otel"
	"github.com/candelahq/candela/pkg/storage"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
)

func TestValidateAuthConfig(t *testing.T) {
	origGCECheck := onGCECheck
	defer func() { onGCECheck = origGCECheck }()

	allEnvs := []string{
		"K_SERVICE", "K_REVISION", "KUBERNETES_SERVICE_HOST",
		"ECS_CONTAINER_METADATA_URI", "ECS_CONTAINER_METADATA_URI_V4",
		"AWS_LAMBDA_FUNCTION_NAME", "CONTAINER_APP_NAME",
		"GAE_ENV", "GAE_INSTANCE",
	}

	tests := []struct {
		name        string
		devMode     bool
		envVar      string
		envVal      string
		cloudRunURL string
		gceCheck    bool
		wantErr     bool
	}{
		{name: "dev mode locally is allowed", devMode: true, wantErr: false},
		{name: "prod mode locally is allowed", devMode: false, wantErr: false},
		{name: "dev mode on Cloud Run K_SERVICE is rejected", devMode: true, envVar: "K_SERVICE", envVal: "candela-server", cloudRunURL: "https://candela.run.app", wantErr: true},
		{name: "prod mode on Cloud Run is allowed", devMode: false, envVar: "K_SERVICE", envVal: "candela-server", cloudRunURL: "https://candela.run.app", wantErr: false},
		{name: "dev mode on Cloud Run without CLOUD_RUN_URL is rejected", devMode: true, envVar: "K_SERVICE", envVal: "candela-server", wantErr: true},
		{name: "prod mode on Cloud Run without CLOUD_RUN_URL warns but succeeds", devMode: false, envVar: "K_SERVICE", envVal: "candela-server", wantErr: false},
		{name: "dev mode on K_REVISION is rejected", devMode: true, envVar: "K_REVISION", envVal: "candela-00001", wantErr: true},
		{name: "dev mode on Kubernetes is rejected", devMode: true, envVar: "KUBERNETES_SERVICE_HOST", envVal: "10.0.0.1", wantErr: true},
		{name: "dev mode on ECS is rejected", devMode: true, envVar: "ECS_CONTAINER_METADATA_URI", envVal: "http://169.254.170.2/v3", wantErr: true},
		{name: "dev mode on ECS v4 is rejected", devMode: true, envVar: "ECS_CONTAINER_METADATA_URI_V4", envVal: "http://169.254.170.2/v4", wantErr: true},
		{name: "dev mode on AWS Lambda is rejected", devMode: true, envVar: "AWS_LAMBDA_FUNCTION_NAME", envVal: "candela-fn", wantErr: true},
		{name: "dev mode on Container Apps is rejected", devMode: true, envVar: "CONTAINER_APP_NAME", envVal: "candela-app", wantErr: true},
		{name: "dev mode on App Engine GAE_ENV is rejected", devMode: true, envVar: "GAE_ENV", envVal: "standard", wantErr: true},
		{name: "dev mode on App Engine GAE_INSTANCE is rejected", devMode: true, envVar: "GAE_INSTANCE", envVal: "instance-1", wantErr: true},
		{name: "dev mode on GCE metadata is rejected", devMode: true, gceCheck: true, wantErr: true},
		{name: "prod mode on GCE metadata is allowed", devMode: false, gceCheck: true, wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, env := range allEnvs {
				t.Setenv(env, "")
			}
			if tt.envVar != "" {
				t.Setenv(tt.envVar, tt.envVal)
			}
			onGCECheck = func() bool { return tt.gceCheck }

			kService := ""
			if tt.envVar == "K_SERVICE" {
				kService = tt.envVal
			}
			err := validateAuthConfig(tt.devMode, kService, tt.cloudRunURL)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateAuthConfig(devMode=%v, kService=%q, cloudRunURL=%q) error = %v, wantErr %v",
					tt.devMode, kService, tt.cloudRunURL, err, tt.wantErr)
			}
		})
	}
}

// ─── CORS Middleware Tests (#640, #628) ──────────────────────────────────────

func TestCORSMiddleware_AuthErrorHasCORS(t *testing.T) {
	// Dummy auth handler that rejects unauthenticated requests with 401.
	authHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"missing authentication"}`, http.StatusUnauthorized)
	})

	allowedOrigins := []string{"https://app.candela.run", "http://localhost:3000"}
	handler := corsMiddleware(authHandler, allowedOrigins)

	req := httptest.NewRequest(http.MethodGet, "/candela.v1.TraceService/ListTraces", nil)
	req.Header.Set("Origin", "https://app.candela.run")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected status 401, got %d", rec.Code)
	}

	// #640: Verify CORS headers are present even when auth fails with 401.
	corsOrigin := rec.Header().Get("Access-Control-Allow-Origin")
	if corsOrigin != "https://app.candela.run" {
		t.Errorf("expected Access-Control-Allow-Origin %q, got %q", "https://app.candela.run", corsOrigin)
	}
	if vary := rec.Header().Get("Vary"); vary != "Origin" {
		t.Errorf("expected Vary %q, got %q", "Origin", vary)
	}
}

func TestCORSMiddleware_PreflightOptions(t *testing.T) {
	innerCalled := false
	innerHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		innerCalled = true
	})

	allowedOrigins := []string{"https://app.candela.run"}
	handler := corsMiddleware(innerHandler, allowedOrigins)

	req := httptest.NewRequest(http.MethodOptions, "/candela.v1.TraceService/ListTraces", nil)
	req.Header.Set("Origin", "https://app.candela.run")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204 No Content for preflight, got %d", rec.Code)
	}
	if innerCalled {
		t.Errorf("expected inner handler not to be called on preflight OPTIONS")
	}

	corsOrigin := rec.Header().Get("Access-Control-Allow-Origin")
	if corsOrigin != "https://app.candela.run" {
		t.Errorf("expected Access-Control-Allow-Origin %q, got %q", "https://app.candela.run", corsOrigin)
	}
	exposeHeaders := rec.Header().Get("Access-Control-Expose-Headers")
	if !strings.Contains(exposeHeaders, "X-Trace-Id") {
		t.Errorf("expected Access-Control-Expose-Headers to contain X-Trace-Id, got %q", exposeHeaders)
	}
}

func TestCORSMiddleware_WildcardOrigin(t *testing.T) {
	innerHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Wildcard configured: must emit "*" without Access-Control-Allow-Credentials.
	handler := corsMiddleware(innerHandler, []string{"*"})

	reqWithOrigin := httptest.NewRequest(http.MethodGet, "/candela.v1.TraceService/ListTraces", nil)
	reqWithOrigin.Header.Set("Origin", "https://arbitrary-client.com")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, reqWithOrigin)

	if got := rec1.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("expected Access-Control-Allow-Origin %q, got %q", "*", got)
	}
	if got := rec1.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("expected empty Access-Control-Allow-Credentials for wildcard, got %q", got)
	}

	// When no Origin is provided, it returns wildcard "*".
	reqNoOrigin := httptest.NewRequest(http.MethodGet, "/candela.v1.TraceService/ListTraces", nil)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, reqNoOrigin)

	if got := rec2.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("expected Access-Control-Allow-Origin %q, got %q", "*", got)
	}
}

func TestCORSMiddleware_DisallowedOrigin(t *testing.T) {
	innerHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := corsMiddleware(innerHandler, []string{"https://app.candela.run"})

	req := httptest.NewRequest(http.MethodGet, "/candela.v1.TraceService/ListTraces", nil)
	req.Header.Set("Origin", "https://unauthorized-attacker.com")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("expected empty Access-Control-Allow-Origin for unauthorized origin, got %q", got)
	}
}

// ─── Metrics Handler Tests (#625, #706) ──────────────────────────────────────

type mockMetricsUserStore struct {
	storage.UserStore
	users map[string]*storage.UserRecord
}

func (m *mockMetricsUserStore) GetUser(_ context.Context, id string) (*storage.UserRecord, error) {
	u, ok := m.users[id]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return u, nil
}

func TestMetricsHandler_Unauthenticated(t *testing.T) {
	store := &mockMetricsUserStore{users: map[string]*storage.UserRecord{}}
	handler := newMetricsHandler(MetricsDeps{
		UserStore: store,
		DevMode:   false,
	})

	req := httptest.NewRequest(http.MethodGet, "/debug/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for unauthenticated caller, got %d", rec.Code)
	}
}

func TestMetricsHandler_NonAdmin(t *testing.T) {
	store := &mockMetricsUserStore{
		users: map[string]*storage.UserRecord{
			"dev-user": {ID: "dev-user", Email: "dev@candela.run", Role: storage.RoleDeveloper},
		},
	}
	handler := newMetricsHandler(MetricsDeps{
		UserStore: store,
		DevMode:   false,
	})

	req := httptest.NewRequest(http.MethodGet, "/debug/metrics", nil)
	ctx := auth.NewContext(req.Context(), &auth.User{ID: "dev-user", Email: "dev@candela.run"})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for non-admin caller, got %d", rec.Code)
	}
}

func TestMetricsHandler_Admin(t *testing.T) {
	store := &mockMetricsUserStore{
		users: map[string]*storage.UserRecord{
			"admin-user": {ID: "admin-user", Email: "admin@candela.run", Role: storage.RoleAdmin},
		},
	}
	handler := newMetricsHandler(MetricsDeps{
		UserStore: store,
		DevMode:   false,
	})

	req := httptest.NewRequest(http.MethodGet, "/debug/metrics", nil)
	ctx := auth.NewContext(req.Context(), &auth.User{ID: "admin-user", Email: "admin@candela.run"})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for admin caller, got %d", rec.Code)
	}

	var payload struct {
		Proxy struct {
			DroppedSpans int64   `json:"dropped_spans"`
			SASpendUSD   float64 `json:"sa_spend_usd"`
		} `json:"proxy"`
		Processor struct {
			DroppedSpans int64 `json:"dropped_spans"`
		} `json:"processor"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("failed to decode metrics response: %v", err)
	}
}

func TestMetricsHandler_NilUserStore_DevMode(t *testing.T) {
	handler := newMetricsHandler(MetricsDeps{
		UserStore: nil,
		DevMode:   true,
	})

	req := httptest.NewRequest(http.MethodGet, "/debug/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 OK when userStore is nil in dev mode, got %d", rec.Code)
	}
}

func TestMetricsHandler_NilUserStore_Prod(t *testing.T) {
	handler := newMetricsHandler(MetricsDeps{
		UserStore: nil,
		DevMode:   false,
	})

	req := httptest.NewRequest(http.MethodGet, "/debug/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden when userStore is nil in prod mode, got %d", rec.Code)
	}
}

// ─── Config Validation & Redaction Tests (#708) ─────────────────────────────

func TestParseConfig_StrictYAMLUnknownFieldRejected(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "top-level unknown field",
			yaml: "unknown_key: true\n",
		},
		{
			name: "typo in server section",
			yaml: "server:\n  prt: 8080\n",
		},
		{
			name: "typo in proxy section",
			yaml: "proxy:\n  enabld: true\n",
		},
		{
			name: "typo in storage section",
			yaml: "storage:\n  bckend: duckdb\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseConfig([]byte(tt.yaml))
			if err == nil {
				t.Fatalf("expected error for unknown YAML field, got nil")
			}
			if !strings.Contains(err.Error(), "parsing config") {
				t.Errorf("expected error message to contain 'parsing config', got: %v", err)
			}
		})
	}
}

func TestParseConfig_ValidKnownFieldsAccepted(t *testing.T) {
	validYAML := `
server:
  host: "127.0.0.1"
  port: 9090

storage:
  backend: "sqlite"
  sqlite:
    path: ":memory:"

proxy:
  enabled: true
  project_id: "test-proj"
  max_content_len: 1024
  max_idle_conns: 100
  max_idle_conns_per_host: 20
  max_conns_per_host: 50
  lmstudio:
    enabled: true
    port: 1234
    models:
      - id: "gpt-4o"
        provider: "openai"
  aws:
    region: "us-east-1"
    profile: "default"

cors:
  allowed_origins:
    - "http://localhost:3000"

notifications:
  slack_webhook_url: "https://hooks.slack.com/services/XXX"
  webhook:
    enabled: true
    endpoint: "https://example.com/webhook"
    secret: "test-secret"
`
	cfg, err := parseConfig([]byte(validYAML))
	if err != nil {
		t.Fatalf("unexpected error parsing valid config: %v", err)
	}

	if cfg.Server.Host != "127.0.0.1" || cfg.Server.Port != 9090 {
		t.Errorf("server config mismatch: %+v", cfg.Server)
	}
	if cfg.Storage.Backend != "sqlite" {
		t.Errorf("storage backend = %q, want 'sqlite'", cfg.Storage.Backend)
	}
	if cfg.Proxy.MaxContentLen != 1024 {
		t.Errorf("max_content_len = %d, want 1024", cfg.Proxy.MaxContentLen)
	}
	if !cfg.Proxy.LMStudio.Enabled || cfg.Proxy.LMStudio.Port != 1234 || len(cfg.Proxy.LMStudio.Models) != 1 {
		t.Errorf("lmstudio config mismatch: %+v", cfg.Proxy.LMStudio)
	}
	if cfg.Proxy.AWS.Region != "us-east-1" {
		t.Errorf("proxy.aws.region = %q, want 'us-east-1'", cfg.Proxy.AWS.Region)
	}
}

func TestParseConfig_EmptyDataUsesDefaults(t *testing.T) {
	cfg, err := parseConfig(nil)
	if err != nil {
		t.Fatalf("unexpected error parsing nil data: %v", err)
	}
	if cfg.Server.Port != 8181 {
		t.Errorf("default port = %d, want 8181", cfg.Server.Port)
	}
	if cfg.Storage.Backend != "duckdb" {
		t.Errorf("default backend = %q, want 'duckdb'", cfg.Storage.Backend)
	}
	if cfg.Catalog.Backend != "config" {
		t.Errorf("default catalog backend = %q, want 'config'", cfg.Catalog.Backend)
	}

	cfg2, err := parseConfig([]byte(""))
	if err != nil {
		t.Fatalf("unexpected error parsing empty bytes: %v", err)
	}
	if cfg2.Server.Port != 8181 {
		t.Errorf("default port for empty bytes = %d, want 8181", cfg2.Server.Port)
	}
}

func TestLogEffectiveConfig_RedactsSecrets(t *testing.T) {
	var buf bytes.Buffer
	testLogger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	origLogger := slog.Default()
	slog.SetDefault(testLogger)
	defer slog.SetDefault(origLogger)

	cfg := &Config{}
	cfg.Server.Host = "0.0.0.0"
	cfg.Server.Port = 8181
	cfg.Storage.Backend = "duckdb"
	cfg.Notifications.SlackWebhookURL = "https://hooks.slack.com/services/SECRET/WEBHOOK/12345"
	cfg.Notifications.Webhook.Enabled = true
	cfg.Notifications.Webhook.Secret = "super-secret-hmac-signing-key"
	cfg.Sinks.OTLP.Enabled = true
	cfg.Sinks.OTLP.Headers = map[string]string{
		"Authorization": "Bearer super-secret-token",
	}

	logEffectiveConfig(cfg)

	output := buf.String()

	// Sensitive values must NOT appear in logs:
	if strings.Contains(output, "https://hooks.slack.com/services/SECRET/WEBHOOK/12345") {
		t.Error("Slack webhook URL was logged unredacted!")
	}
	if strings.Contains(output, "super-secret-hmac-signing-key") {
		t.Error("Webhook HMAC secret was logged unredacted!")
	}
	if strings.Contains(output, "super-secret-token") {
		t.Error("OTLP authorization header was logged unredacted!")
	}

	// Redacted indicators must appear:
	if !strings.Contains(output, "notifications.slack=[CONFIGURED]") {
		t.Errorf("expected notifications.slack=[CONFIGURED] in log output, got: %s", output)
	}
	if !strings.Contains(output, "notifications.webhook_secret=[REDACTED]") {
		t.Errorf("expected notifications.webhook_secret=[REDACTED] in log output, got: %s", output)
	}
	if !strings.Contains(output, "sinks.otlp_headers_configured=true") {
		t.Errorf("expected sinks.otlp_headers_configured=true in log output, got: %s", output)
	}
}

func TestParseConfig_SQLiteDSNAlias(t *testing.T) {
	yamlData := `
storage:
  backend: sqlite
  sqlite:
    dsn: ":memory:"
`
	t.Setenv("CANDELA_ADMIN_ADDR", "")
	cfg, err := parseConfig([]byte(yamlData))
	if err != nil {
		t.Fatalf("unexpected error parsing dsn alias: %v", err)
	}
	if cfg.Storage.SQLite.Path != ":memory:" {
		t.Errorf("expected sqlite.path to be ':memory:', got %q", cfg.Storage.SQLite.Path)
	}
}

func TestLoadConfig_AllConfigFiles(t *testing.T) {
	configFiles := []string{
		"../../config.yaml",
		"../../test/functional/test_config.yaml",
		"../../deploy/config.production.yaml",
		"../../deploy/config.production.example.yaml",
	}

	for _, path := range configFiles {
		t.Run(path, func(t *testing.T) {
			t.Setenv("CANDELA_CONFIG", path)
			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("failed to load %s: %v", path, err)
			}
			if cfg == nil {
				t.Fatalf("expected non-nil config for %s", path)
			}
		})
	}
}

func TestParseConfig_MultipleDocumentsRejected(t *testing.T) {
	yamlData := `
server:
  port: 8181
---
server:
  port: 8282
`
	_, err := parseConfig([]byte(yamlData))
	if err == nil {
		t.Fatal("expected error for multiple YAML documents, got nil")
	}
	if !strings.Contains(err.Error(), "multiple YAML documents not supported") {
		t.Errorf("expected error to mention multiple YAML documents, got: %v", err)
	}
}

func TestParseConfig_GatewayHardeningEnvVars(t *testing.T) {
	yamlData := `
proxy:
  max_request_body_bytes: 1048576
  passthrough_headers:
    - X-Existing-Header
`
	t.Setenv("CANDELA_MAX_REQUEST_BODY_BYTES", "33554432")
	t.Setenv("CANDELA_PASSTHROUGH_HEADERS", "X-Corporate-BU, X-Team-ID , ")

	t.Setenv("CANDELA_ADMIN_ADDR", "")
	cfg, err := parseConfig([]byte(yamlData))
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}
	if cfg.Proxy.MaxRequestBodyBytes != 33554432 {
		t.Errorf("MaxRequestBodyBytes = %d, want 33554432", cfg.Proxy.MaxRequestBodyBytes)
	}
	wantHeaders := []string{"X-Existing-Header", "X-Corporate-BU", "X-Team-ID"}
	if len(cfg.Proxy.PassthroughHeaders) != len(wantHeaders) {
		t.Fatalf("PassthroughHeaders = %v, want %v", cfg.Proxy.PassthroughHeaders, wantHeaders)
	}
	for i, w := range wantHeaders {
		if cfg.Proxy.PassthroughHeaders[i] != w {
			t.Errorf("PassthroughHeaders[%d] = %q, want %q", i, cfg.Proxy.PassthroughHeaders[i], w)
		}
	}
}

func TestParseConfig_Phase3PostgresDorisBFF(t *testing.T) {
	yamlData := `
server:
  port: 8181
  admin_addr: ":9090"
storage:
  backend: tiered
  postgres:
    dsn: "postgres://user:pass@localhost:5432/candela"
    max_conns: 8
    retention_days: 7
    user_cache_ttl: "20s"
    include_content: false
  doris:
    fe_url: "http://doris-fe.local:8030"
    reader_dsn: "candela@tcp(doris-fe.local:9030)/candela"
    database: candela
    table: llm_spans
    username: writer
    allowed_be_host_pattern: "*.doris.svc.cluster.local:8040"
    flush_interval: "15s"
    flush_rows: 5000
    flush_bytes: 8388608
    group_commit: async_mode
    hot_window_days: 7
catalog:
  backend: postgres
user_store:
  backend: postgres
project_store:
  backend: postgres
proxy:
  include_content: false
service_accounts:
  strict_budget: true
sinks:
  otlp:
    enabled: true
    include_content: false
auth:
  auto_provision_users: true
  default_user_daily_budget_usd: 25
  admin_role_claim: "roles"
  admin_role_value: "admin"
  bff:
    enabled: true
    issuer: "https://idp.example.com"
    client_id: "candela-bff"
    client_key_file: "/etc/candela/client-key.json"
    redirect_url: "https://candela.example.com/auth/callback"
    post_logout_url: "https://candela.example.com/login"
`
	t.Setenv("CANDELA_ADMIN_ADDR", "")
	cfg, err := parseConfig([]byte(yamlData))
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}
	if cfg.Server.AdminAddr != ":9090" {
		t.Errorf("AdminAddr = %q, want :9090", cfg.Server.AdminAddr)
	}
	if cfg.Storage.Backend != "tiered" {
		t.Errorf("Storage.Backend = %q, want tiered", cfg.Storage.Backend)
	}
	if cfg.Storage.Postgres.MaxConns != 8 || cfg.Storage.Postgres.RetentionDays != 7 {
		t.Errorf("Postgres config mismatch: %+v", cfg.Storage.Postgres)
	}
	if cfg.Storage.Doris.FlushRows != 5000 || cfg.Storage.Doris.HotWindowDays != 7 {
		t.Errorf("Doris config mismatch: %+v", cfg.Storage.Doris)
	}
	if cfg.Catalog.Backend != "postgres" || cfg.UserStore.Backend != "postgres" || cfg.ProjectStore.Backend != "postgres" {
		t.Errorf("Postgres store backends not set: cat=%s user=%s proj=%s", cfg.Catalog.Backend, cfg.UserStore.Backend, cfg.ProjectStore.Backend)
	}
	if !cfg.ServiceAccounts.StrictBudget {
		t.Error("expected ServiceAccounts.StrictBudget = true")
	}
	if cfg.Proxy.IncludeContent || cfg.Sinks.OTLP.IncludeContent {
		t.Error("expected IncludeContent = false")
	}
	if !cfg.Auth.BFF.Enabled || cfg.Auth.BFF.ClientKeyFile != "/etc/candela/client-key.json" {
		t.Errorf("BFF config mismatch: %+v", cfg.Auth.BFF)
	}
	if !cfg.Auth.AutoProvisionUsers || cfg.Auth.DefaultUserDailyBudgetUSD != 25 || cfg.Auth.AdminRoleValue != "admin" {
		t.Errorf("Provision config mismatch: auto=%v budget=%v val=%s", cfg.Auth.AutoProvisionUsers, cfg.Auth.DefaultUserDailyBudgetUSD, cfg.Auth.AdminRoleValue)
	}

	if err := applyCLIFlags(cfg, []string{"--backend=postgres", "--admin-addr=127.0.0.1:9091"}); err != nil {
		t.Fatalf("applyCLIFlags failed: %v", err)
	}
	if cfg.Storage.Backend != "postgres" || cfg.Server.AdminAddr != "127.0.0.1:9091" {
		t.Errorf("applyCLIFlags did not override: backend=%q admin=%q", cfg.Storage.Backend, cfg.Server.AdminAddr)
	}
}

func TestParseConfig_BFFEnvOverrides(t *testing.T) {
	t.Setenv("CANDELA_ADMIN_ADDR", ":9191")
	t.Setenv("CANDELA_STORAGE_BACKEND", "postgres")
	t.Setenv("CANDELA_POSTGRES_DSN", "postgres://env-dsn")
	t.Setenv("CANDELA_STRICT_SA_BUDGET", "true")
	t.Setenv("CANDELA_AUTO_PROVISION_USERS", "true")
	t.Setenv("OIDC_ISSUER", "https://oidc.example.com")
	t.Setenv("OIDC_CLIENT_ID", "env-client")
	t.Setenv("OIDC_REDIRECT_URL", "https://app.example.com/auth/callback")
	t.Setenv("OIDC_POST_LOGOUT_URL", "https://app.example.com/login")
	t.Setenv("OIDC_CLIENT_KEY_FILE", "/var/run/secrets/oidc.json")

	cfg, err := parseConfig(nil)
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}
	if cfg.Server.AdminAddr != ":9191" || cfg.Storage.Backend != "postgres" || cfg.Storage.Postgres.DSN != "postgres://env-dsn" {
		t.Errorf("env overrides mismatch: admin=%q backend=%q dsn=%q", cfg.Server.AdminAddr, cfg.Storage.Backend, cfg.Storage.Postgres.DSN)
	}
	if !cfg.ServiceAccounts.StrictBudget || !cfg.Auth.AutoProvisionUsers {
		t.Errorf("bool env overrides mismatch: strict=%v autoprovision=%v", cfg.ServiceAccounts.StrictBudget, cfg.Auth.AutoProvisionUsers)
	}
	if cfg.Auth.BFF.Issuer != "https://oidc.example.com" || cfg.Auth.BFF.ClientID != "env-client" || cfg.Auth.BFF.ClientKeyFile != "/var/run/secrets/oidc.json" {
		t.Errorf("OIDC env overrides mismatch: %+v", cfg.Auth.BFF)
	}
}

func TestParseConfig_DorisGroupCommitEnvOverride(t *testing.T) {
	t.Setenv("CANDELA_DORIS_GROUP_COMMIT", "off_mode")
	cfg, err := parseConfig(nil)
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}
	if cfg.Storage.Doris.GroupCommit != "off_mode" {
		t.Errorf("Storage.Doris.GroupCommit = %q, want off_mode", cfg.Storage.Doris.GroupCommit)
	}
}

func TestAdminMuxAndCORSCredentials(t *testing.T) {
	promStub := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("candela_test_metric 1\n"))
	})
	adminMux := newAdminMux(promStub, newHealthzHandler(), newReadyzHandler(nil, nil, nil))

	for _, tc := range []struct {
		path       string
		wantStatus int
		wantBody   string
	}{
		{"/metrics", http.StatusOK, "candela_test_metric 1"},
		{"/healthz", http.StatusOK, `"status": "ok"`},
		{"/readyz", http.StatusOK, `"status": "ready"`},
	} {
		rec := httptest.NewRecorder()
		adminMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), tc.wantBody) {
			t.Errorf("%s -> %d %q, want %d containing %q", tc.path, rec.Code, rec.Body.String(), tc.wantStatus, tc.wantBody)
		}
	}

	h := corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), []string{"https://ui.example.com"})
	req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	req.Header.Set("Origin", "https://ui.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("Access-Control-Allow-Credentials = %q, want true", got)
	}
}

func TestParseConfig_ContainerEnvFallbacksAndPasswordFiles(t *testing.T) {
	dir := t.TempDir()
	writerPassFile := filepath.Join(dir, "doris-writer-pw")
	readerPassFile := filepath.Join(dir, "doris-reader-pw")
	if err := os.WriteFile(writerPassFile, []byte("  writer-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readerPassFile, []byte("reader-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PORT", "8080")
	t.Setenv("ADMIN_PORT", "9090")
	t.Setenv("DATABASE_URL", "postgres://app:pw@pg.internal:5432/candela")
	t.Setenv("CANDELA_CATALOG_BACKEND", "postgres")
	t.Setenv("CANDELA_DORIS_DATABASE", "analytics")
	t.Setenv("CANDELA_DORIS_USERNAME", "doris_writer")
	t.Setenv("CANDELA_DORIS_PASSWORD_FILE", writerPassFile)
	t.Setenv("CANDELA_DORIS_READER_HOST", "doris-fe.internal")
	t.Setenv("CANDELA_DORIS_READER_USER", "doris_reader")
	t.Setenv("CANDELA_DORIS_READER_PASSWORD_FILE", readerPassFile)
	t.Setenv("CANDELA_OIDC_ISSUER", "https://issuer.example.com")
	t.Setenv("CANDELA_OIDC_AUDIENCE", "candela-api")
	t.Setenv("CANDELA_GOOGLE_OIDC_AUDIENCE", "https://candela.example.com")

	// PORT=8080 overrides default port 8181 when YAML left port unset or 8181.
	yamlDefault := []byte("server:\n  port: 8181\n")
	cfg, err := parseConfig(yamlDefault)
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("Server.Port = %d, want 8080", cfg.Server.Port)
	}
	if cfg.Server.AdminAddr != ":9090" {
		t.Errorf("Server.AdminAddr = %q, want :9090", cfg.Server.AdminAddr)
	}
	if cfg.Storage.Postgres.DSN != "postgres://app:pw@pg.internal:5432/candela" {
		t.Errorf("Postgres DSN = %q", cfg.Storage.Postgres.DSN)
	}
	if cfg.Catalog.Postgres.DSN != cfg.Storage.Postgres.DSN {
		t.Errorf("Catalog Postgres DSN = %q, want %q", cfg.Catalog.Postgres.DSN, cfg.Storage.Postgres.DSN)
	}
	if cfg.Storage.Doris.Password != "writer-secret" {
		t.Errorf("Doris Password = %q, want writer-secret", cfg.Storage.Doris.Password)
	}
	wantReaderDSN := "doris_reader:reader-secret@tcp(doris-fe.internal:9030)/analytics?parseTime=true"
	if cfg.Storage.Doris.ReaderDSN != wantReaderDSN {
		t.Errorf("Doris ReaderDSN = %q, want %q", cfg.Storage.Doris.ReaderDSN, wantReaderDSN)
	}
	if len(cfg.Auth.Resolvers) != 2 {
		t.Fatalf("expected 2 resolvers injected from env, got %+v", cfg.Auth.Resolvers)
	}
	if cfg.Auth.Resolvers[0].Type != "oidc" || cfg.Auth.Resolvers[0].Issuer != "https://issuer.example.com" || cfg.Auth.Resolvers[0].Audience != "candela-api" {
		t.Errorf("OIDC resolver mismatch: %+v", cfg.Auth.Resolvers[0])
	}
	if cfg.Auth.Resolvers[1].Type != "google_oidc" || cfg.Auth.Resolvers[1].Audience != "https://candela.example.com" {
		t.Errorf("google_oidc resolver mismatch: %+v", cfg.Auth.Resolvers[1])
	}

	// Explicit non-8181 YAML port must NOT be overwritten by PORT env var.
	cfgCustomPort, err := parseConfig([]byte("server:\n  port: 9100\n"))
	if err != nil {
		t.Fatalf("parseConfig custom port failed: %v", err)
	}
	if cfgCustomPort.Server.Port != 9100 {
		t.Errorf("explicit Server.Port = %d, want 9100", cfgCustomPort.Server.Port)
	}

	// --config flag loads explicit YAML path.
	cfgPath := filepath.Join(dir, "mounted.yaml")
	if err := os.WriteFile(cfgPath, []byte("server:\n  port: 9200\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	flags, err := parseCLIFlags([]string{"--config", cfgPath, "--backend=postgres"})
	if err != nil {
		t.Fatalf("parseCLIFlags failed: %v", err)
	}
	loaded, err := loadConfigFromPath(flags.configPath)
	if err != nil {
		t.Fatalf("loadConfigFromPath failed: %v", err)
	}
	flags.apply(loaded)
	if loaded.Server.Port != 9200 || loaded.Storage.Backend != "postgres" {
		t.Errorf("loaded --config mismatch: port=%d backend=%q", loaded.Server.Port, loaded.Storage.Backend)
	}

	// Explicit missing --config path must return an error instead of falling back to defaults.
	if _, err := loadConfigFromPath(filepath.Join(dir, "does-not-exist.yaml")); err == nil {
		t.Error("expected loadConfigFromPath to fail for non-existent explicit path")
	}

	// OIDC issuer without audience must not append a bearer oidc resolver.
	t.Setenv("CANDELA_OIDC_AUDIENCE", "")
	t.Setenv("CANDELA_GOOGLE_OIDC_AUDIENCE", "")
	cfgNoAud, err := parseConfig([]byte("server:\n  port: 8181\n"))
	if err != nil {
		t.Fatalf("parseConfig without OIDC audience: %v", err)
	}
	for _, r := range cfgNoAud.Auth.Resolvers {
		if r.Type == "oidc" {
			t.Errorf("expected no oidc bearer resolver when CANDELA_OIDC_AUDIENCE is empty, got %+v", r)
		}
	}
}

func TestOTelSetup_ProxyMetrics_NoPanicAndPromScrape(t *testing.T) {
	reg := promclient.NewRegistry()
	shutdown, err := candelaotel.Setup(context.Background(), candelaotel.Config{
		ServiceName:    "candela-server",
		ServiceVersion: "test",
		Registry:       reg,
	})
	if err != nil {
		t.Fatalf("candelaotel.Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	pm, err := candelaotel.NewProxyMetrics(otel.GetMeterProvider())
	if err != nil {
		t.Fatalf("NewProxyMetrics(otel.GetMeterProvider()): %v", err)
	}
	pm.PromptTokens.Add(context.Background(), 42)
	pm.CacheReadTokens.Add(context.Background(), 12)

	adminMux := newAdminMux(promhttp.HandlerFor(reg, promhttp.HandlerOpts{}), newHealthzHandler(), newReadyzHandler(nil, nil, nil))
	rec := httptest.NewRecorder()
	adminMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"candela_proxy_prompt_tokens_total", "candela_proxy_cache_read_tokens_total"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected /metrics to contain %q, got:\n%s", want, body)
		}
	}
}
