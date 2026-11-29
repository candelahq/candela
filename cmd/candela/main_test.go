package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/costcalc"
	"github.com/candelahq/candela/pkg/processor"
	"github.com/candelahq/candela/pkg/proxy"
	"github.com/candelahq/candela/pkg/runtime"
	"github.com/candelahq/candela/pkg/storage"
	sqlitestore "github.com/candelahq/candela/pkg/storage/sqlite"
)

func TestLoadConfig_ValidFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "candela.yaml")
	err := os.WriteFile(cfgPath, []byte(`
remote: https://candela-xxx.run.app
audience: "123456.apps.googleusercontent.com"
port: 9090
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Remote != "https://candela-xxx.run.app" {
		t.Errorf("Remote = %q, want %q", cfg.Remote, "https://candela-xxx.run.app")
	}
	if cfg.Audience != "123456.apps.googleusercontent.com" {
		t.Errorf("Audience = %q, want %q", cfg.Audience, "123456.apps.googleusercontent.com")
	}
	if cfg.Port != 9090 {
		t.Errorf("Port = %d, want 9090", cfg.Port)
	}
}

func TestLoadConfig_IndentedYAML(t *testing.T) {
	// Terraform output produces indented YAML — verify we handle that.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "candela.yaml")
	err := os.WriteFile(cfgPath, []byte(`
    # ~/.config/candela/config.yaml
    remote: https://candela-abc.run.app
    audience: 7890.apps.googleusercontent.com
    port: 8181
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Remote != "https://candela-abc.run.app" {
		t.Errorf("Remote = %q, want %q", cfg.Remote, "https://candela-abc.run.app")
	}
	if cfg.Audience != "7890.apps.googleusercontent.com" {
		t.Errorf("Audience = %q, want %q", cfg.Audience, "7890.apps.googleusercontent.com")
	}
	if cfg.Port != 8181 {
		t.Errorf("Port = %d, want 8181", cfg.Port)
	}
}

func TestLoadConfig_MissingFile(t *testing.T) {
	cfg, err := loadConfig("/nonexistent/path/candela.yaml")
	if err != nil {
		t.Fatalf("unexpected error for missing file: %v", err)
	}

	// Should return empty config, not panic.
	if cfg.Remote != "" {
		t.Errorf("Remote = %q, want empty for missing file", cfg.Remote)
	}
	if cfg.Audience != "" {
		t.Errorf("Audience = %q, want empty for missing file", cfg.Audience)
	}
	if cfg.Port != 0 {
		t.Errorf("Port = %d, want 0 for missing file", cfg.Port)
	}
}

func TestLoadConfig_EmptyPath(t *testing.T) {
	// Unset env var to test default path fallback.
	t.Setenv("CANDELA_CONFIG", "")
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("unexpected error for empty path: %v", err)
	}

	// Should not panic; returns empty or default config.
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
}

func TestLoadConfig_InvalidYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "candela.yaml")
	err := os.WriteFile(cfgPath, []byte(`{{{not valid yaml`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(cfgPath)
	if err == nil {
		t.Fatal("expected error for invalid YAML, got nil")
	}
	if cfg != nil {
		t.Errorf("expected nil config on error, got %+v", cfg)
	}
	if !strings.Contains(err.Error(), cfgPath) {
		t.Errorf("expected error to contain %q, got %q", cfgPath, err.Error())
	}
	if !strings.Contains(err.Error(), "failed to parse config file") {
		t.Errorf("expected error to contain 'failed to parse config file', got %q", err.Error())
	}
}

func TestLoadConfig_EnvVar(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "custom.yaml")
	err := os.WriteFile(cfgPath, []byte(`
remote: https://env-test.run.app
audience: env-audience
port: 7777
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("CANDELA_CONFIG", cfgPath)
	cfg, err := loadConfig("") // Empty path should fall back to env var.
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Remote != "https://env-test.run.app" {
		t.Errorf("Remote = %q, want %q", cfg.Remote, "https://env-test.run.app")
	}
}

func TestLoadConfig_PartialConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "candela.yaml")
	err := os.WriteFile(cfgPath, []byte(`
remote: https://partial.run.app
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Remote != "https://partial.run.app" {
		t.Errorf("Remote = %q, want %q", cfg.Remote, "https://partial.run.app")
	}
	if cfg.Audience != "" {
		t.Errorf("Audience = %q, want empty", cfg.Audience)
	}
	if cfg.Port != 0 {
		t.Errorf("Port = %d, want 0", cfg.Port)
	}
}

func TestLoadConfig_LocalUpstream(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "candela.yaml")
	err := os.WriteFile(cfgPath, []byte(`
remote: https://candela-xxx.run.app
audience: test-audience
local_upstream: "http://127.0.0.1:11434"
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.LocalUpstream != "http://127.0.0.1:11434" {
		t.Errorf("LocalUpstream = %q, want %q", cfg.LocalUpstream, "http://127.0.0.1:11434")
	}
}

func TestSingleJoiningSlash(t *testing.T) {
	tests := []struct {
		a, b string
		want string
	}{
		// Basic cases
		{"/api", "/v1/models", "/api/v1/models"},
		{"", "/v1/chat", "/v1/chat"},
		{"/", "/v1/chat", "/v1/chat"},

		// Slash normalization
		{"/api/", "/v1/models", "/api/v1/models"},
		{"/api", "v1/models", "/api/v1/models"},
		{"/api/", "v1/models", "/api/v1/models"},

		// Root paths
		{"", "/", "/"},
		{"/", "/", "/"},
		{"", "", "/"},
	}

	for _, tt := range tests {
		t.Run(tt.a+"_"+tt.b, func(t *testing.T) {
			got := singleJoiningSlash(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("singleJoiningSlash(%q, %q) = %q, want %q", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestLoadConfig_RuntimeManagement(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "candela.yaml")
	err := os.WriteFile(cfgPath, []byte(`
remote: https://candela-xxx.run.app
audience: test-audience
port: 8181
runtime_backend: ollama
runtime_config:
  host: 127.0.0.1
  port: 11434
runtime_manage:
  auto_start: true
  auto_pull: true
  health_interval: 15s
  models:
    - llama3.2:8b
    - codellama:13b
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.RuntimeBackend != "ollama" {
		t.Errorf("RuntimeBackend = %q, want %q", cfg.RuntimeBackend, "ollama")
	}
	if cfg.RuntimeConfig.Host != "127.0.0.1" {
		t.Errorf("RuntimeConfig.Host = %q, want %q", cfg.RuntimeConfig.Host, "127.0.0.1")
	}
	if cfg.RuntimeConfig.Port != 11434 {
		t.Errorf("RuntimeConfig.Port = %d, want 11434", cfg.RuntimeConfig.Port)
	}
	if !cfg.RuntimeManage.AutoStart {
		t.Error("RuntimeManage.AutoStart should be true")
	}
	if !cfg.RuntimeManage.AutoPull {
		t.Error("RuntimeManage.AutoPull should be true")
	}
	if len(cfg.RuntimeManage.Models) != 2 {
		t.Fatalf("RuntimeManage.Models = %v, want 2 entries", cfg.RuntimeManage.Models)
	}
	if cfg.RuntimeManage.Models[0] != "llama3.2:8b" {
		t.Errorf("Models[0] = %q, want %q", cfg.RuntimeManage.Models[0], "llama3.2:8b")
	}
}

func TestStopProcess_NoPIDFile(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "candela.pid")

	// No PID file → stopProcess should return nil (nothing to stop).
	if err := stopProcess(pidPath); err != nil {
		t.Fatalf("stopProcess returned error for missing PID file: %v", err)
	}
}

func TestStopProcess_InvalidPIDFile(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "candela.pid")

	if err := os.WriteFile(pidPath, []byte("not-a-number"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := stopProcess(pidPath); err != nil {
		t.Fatalf("stopProcess returned error for invalid PID file: %v", err)
	}

	// PID file should be cleaned up.
	if _, err := os.Stat(pidPath); err == nil {
		t.Error("expected invalid PID file to be removed")
	}
}

func TestStopProcess_StalePID(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "candela.pid")

	// PID 99999999 is extremely unlikely to be a real process.
	if err := os.WriteFile(pidPath, []byte("99999999"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify the PID is indeed not running before proceeding.
	proc, err := os.FindProcess(99999999)
	if err == nil && proc.Signal(syscall.Signal(0)) == nil {
		t.Skip("PID 99999999 unexpectedly exists — skipping")
	}

	if err := stopProcess(pidPath); err != nil {
		t.Fatalf("stopProcess returned error for stale PID: %v", err)
	}

	// PID file should be cleaned up.
	if _, err := os.Stat(pidPath); err == nil {
		t.Error("expected stale PID file to be removed")
	}
}

func TestStopProcess_LiveProcess(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "candela.pid")

	cmd := helperProcessCommand("wait")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	pid := cmd.Process.Pid

	// Reap the child in background so the zombie is cleaned up and
	// Signal(0) correctly returns an error for a dead process.
	waitDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-waitDone
	})

	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pid)), 0o644); err != nil {
		t.Fatal(err)
	}

	// stopProcess should SIGTERM it and wait for exit.
	if err := stopProcess(pidPath); err != nil {
		t.Fatalf("stopProcess returned error for live process: %v", err)
	}

	// Wait for the child to be reaped.
	<-waitDone

	// Process should be dead now.
	if processRunning(pid) {
		t.Error("expected process to be dead after stopProcess")
	}

	// PID file should be cleaned up.
	if _, err := os.Stat(pidPath); err == nil {
		t.Error("expected PID file to be removed after stopping")
	}
}

func TestStopProcess_VerifiesExitBeforeReturn(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "candela.pid")

	// Start a short-lived process that will exit on its own before
	// the SIGTERM wait loop completes, testing the "dies mid-wait" path.
	cmd := helperProcessCommand("short")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start process: %v", err)
	}
	pid := cmd.Process.Pid

	// Reap in background.
	go func() { _ = cmd.Wait() }()

	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pid)), 0o644); err != nil {
		t.Fatal(err)
	}

	// stopProcess should handle the process dying mid-wait gracefully.
	if err := stopProcess(pidPath); err != nil {
		t.Fatalf("stopProcess returned error: %v", err)
	}

	// PID file must be gone — this is the key invariant that prevents
	// the race condition (cmdStart checks for existing PID files).
	if _, err := os.Stat(pidPath); err == nil {
		t.Error("PID file must be removed before stopProcess returns")
	}
}

func helperProcessCommand(mode string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess", "--", mode)
	cmd.Env = append(os.Environ(), "CANDELA_HELPER_PROCESS=1")
	configureBackgroundCommand(cmd) // CREATE_NEW_PROCESS_GROUP on Windows — prevents CTRL_BREAK_EVENT from leaking to the parent shell
	return cmd
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("CANDELA_HELPER_PROCESS") != "1" {
		return
	}
	if len(os.Args) == 0 {
		os.Exit(2)
	}
	mode := os.Args[len(os.Args)-1]
	switch mode {
	case "wait":
		select {}
	case "short":
		time.Sleep(100 * time.Millisecond)
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func TestParseConfigFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "empty args",
			args: []string{},
			want: "",
		},
		{
			name: "no config flag",
			args: []string{"--port", "9090", "--verbose"},
			want: "",
		},
		{
			name: "space-separated --config",
			args: []string{"--port", "9090", "--config", "/path/to/candela.yaml"},
			want: "/path/to/candela.yaml",
		},
		{
			name: "equals-separated --config=",
			args: []string{"--config=/custom/config.yaml", "--port", "9090"},
			want: "/custom/config.yaml",
		},
		{
			name: "trailing --config without value",
			args: []string{"--port", "9090", "--config"},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseConfigFlag(tt.args)
			if got != tt.want {
				t.Errorf("parseConfigFlag(%v) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}

func TestResolvePort_WithConfigFlag(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "custom.yaml")
	if err := os.WriteFile(cfgPath, []byte("port: 9999\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Explicit --port wins over --config file.
	p := resolvePort([]string{"--config", cfgPath, "--port", "7777"})
	if p != 7777 {
		t.Errorf("resolvePort = %d, want 7777 (explicit flag wins)", p)
	}

	// 2. Config port used when --port omitted.
	p = resolvePort([]string{"--config", cfgPath})
	if p != 9999 {
		t.Errorf("resolvePort = %d, want 9999 (from --config)", p)
	}

	// 3. Config with equals syntax.
	p = resolvePort([]string{"--config=" + cfgPath})
	if p != 9999 {
		t.Errorf("resolvePort = %d, want 9999 (from --config=)", p)
	}
}

func TestThoughtCaptureWriter_BoundedBuffer(t *testing.T) {
	rec := httptest.NewRecorder()
	cw := &thoughtCaptureWriter{
		ResponseWriter: rec,
		buf:            &bytes.Buffer{},
		maxBytes:       8,
	}

	if _, err := cw.Write([]byte("12345")); err != nil {
		t.Fatalf("first write failed: %v", err)
	}
	if _, err := cw.Write([]byte("67890abcd")); err != nil {
		t.Fatalf("second write failed: %v", err)
	}

	if got := cw.buf.String(); got != "12345678" {
		t.Errorf("captured buffer = %q, want %q (bounded at maxBytes=8)", got, "12345678")
	}
	if got := rec.Body.String(); got != "1234567890abcd" {
		t.Errorf("downstream response = %q, want full payload %q", got, "1234567890abcd")
	}
}

func TestConfig_MaxRequestBodyBytes(t *testing.T) {
	var def Config
	if got := def.maxRequestBodyBytes(); got != 32<<20 {
		t.Errorf("default maxRequestBodyBytes() = %d, want %d", got, 32<<20)
	}
	custom := Config{MaxRequestBodyBytes: 4096}
	if got := custom.maxRequestBodyBytes(); got != 4096 {
		t.Errorf("custom maxRequestBodyBytes() = %d, want 4096", got)
	}
}

func TestLMHandler_MaxRequestBodyBytes(t *testing.T) {
	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o","object":"model"}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remoteSrv.Close()

	h := newLMHandler(nil, proxyTo(remoteSrv.URL), nil, nil, nil, nil, nil, false, 0)
	h.maxRequestBodyBytes = 256
	defer h.Close()

	smallPayload := `{"model":"gpt-4o","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
	reqSmall := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(smallPayload))
	reqSmall.Header.Set("Content-Type", "application/json")
	recSmall := httptest.NewRecorder()
	h.ServeHTTP(recSmall, reqSmall)
	if recSmall.Code != http.StatusOK {
		t.Fatalf("small request status = %d, want 200; body = %s", recSmall.Code, recSmall.Body.String())
	}

	largePayload := fmt.Sprintf(`{"model":"gpt-4o","max_tokens":10,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("x", 300))
	reqLarge := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(largePayload))
	reqLarge.Header.Set("Content-Type", "application/json")
	recLarge := httptest.NewRecorder()
	h.ServeHTTP(recLarge, reqLarge)
	if recLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("large request status = %d, want 413; body = %s", recLarge.Code, recLarge.Body.String())
	}
}

func TestLMHandler_LocalSpanCapture_AllowsMaxTokensExpansion(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"chatcmpl-local","model":"llama3.2:3b","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	}))
	defer upstream.Close()

	store, err := sqlitestore.New(sqlitestore.Config{Path: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	calc := costcalc.New()
	proc := processor.New([]storage.SpanWriter{store}, calc, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go proc.Run(ctx)
	defer proc.Stop()

	const limit int64 = 128
	mock := &lmMockRuntime{models: []runtime.Model{{ID: "llama3.2:3b"}}}
	mgr := runtime.NewManager(mock, runtime.ManagerConfig{HealthCheck: 10 * 1e9})
	_ = mgr.Start(context.Background())
	defer func() { _ = mgr.Stop(context.Background()) }()

	localProxy := proxyTo(upstream.URL)
	localHandler := newSpanCaptureWithLimit(localProxy, proc, nil, limit)
	h := newLMHandler(mgr, nil, localProxy, localHandler, nil, nil, nil, true, 8192)
	h.maxRequestBodyBytes = limit
	h.localModels.Store(map[string]bool{"llama3.2:3b": true})
	defer h.Close()

	// Construct a request of exact limit bytes without max_tokens so serveChat expands it past 128 bytes.
	prefix := `{"model":"llama3.2:3b","messages":[{"role":"user","content":"`
	suffix := `"}]}`
	padLen := int(limit) - len(prefix) - len(suffix)
	payload := prefix + strings.Repeat("a", padLen) + suffix
	if int64(len(payload)) != limit {
		t.Fatalf("payload len = %d, want %d", len(payload), limit)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (expanded body should be accepted by spanCapture); body = %s", rec.Code, rec.Body.String())
	}

	// Wait for the async span emission goroutine to submit before defer proc.Stop() closes its channel.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		spans, searchErr := store.SearchSpans(ctx, storage.SpanQuery{
			ProjectID: "local",
			StartTime: time.Now().Add(-1 * time.Minute),
			EndTime:   time.Now().Add(1 * time.Minute),
			Kind:      storage.SpanKindLLM,
			PageSize:  10,
		})
		if searchErr == nil && len(spans.Spans) > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for async span submission")
}

func TestSpanCapture_MaxRequestBodyBytes_RejectsWithoutForwarding(t *testing.T) {
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	proc := processor.New(nil, costcalc.New(), 10)
	handler := newSpanCaptureWithLimit(next, proc, nil, 64)

	oversized := fmt.Sprintf(`{"model":"llama3.2:3b","messages":[{"role":"user","content":%q}]}`, strings.Repeat("z", 128))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(oversized))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body = %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("next handler was called after MaxBytesReader overflow; should reject without forwarding")
	}
}

func TestBuildCloudProxy_MaxRequestBodyBytes(t *testing.T) {
	cfgDefault := Config{
		Providers: []LocalProvider{{Name: "anthropic-direct", Models: []string{"claude-sonnet-4"}}},
	}
	cpDef, _, _ := buildCloudProxy(cfgDefault, nil)
	if cpDef == nil {
		t.Fatal("expected buildCloudProxy to succeed for anthropic-direct")
	}
	if cpDef.MaxRequestBodyBytes() != proxy.DefaultMaxRequestBodyBytes {
		t.Errorf("default MaxRequestBodyBytes() = %d, want %d", cpDef.MaxRequestBodyBytes(), proxy.DefaultMaxRequestBodyBytes)
	}

	const wantLimit int64 = 64 << 20
	cfgCustom := Config{
		Providers:           []LocalProvider{{Name: "anthropic-direct", Models: []string{"claude-sonnet-4"}}},
		MaxRequestBodyBytes: wantLimit,
	}
	cpCustom, _, _ := buildCloudProxy(cfgCustom, nil)
	if cpCustom == nil {
		t.Fatal("expected buildCloudProxy with custom limit to succeed for anthropic-direct")
	}
	if cpCustom.MaxRequestBodyBytes() != wantLimit {
		t.Errorf("custom MaxRequestBodyBytes() = %d, want %d", cpCustom.MaxRequestBodyBytes(), wantLimit)
	}
}
