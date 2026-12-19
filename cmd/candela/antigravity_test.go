package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type failingRoundTripper struct{ err error }

func (f failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestAntigravityGatewayURL(t *testing.T) {
	if got := antigravityGatewayURL(8181); got != "http://127.0.0.1:8181/proxy/gemini-vertex" {
		t.Errorf("antigravityGatewayURL(8181) = %q", got)
	}
	if got := antigravityGatewayURL(8182); got != "http://127.0.0.1:8182/proxy/gemini-vertex" {
		t.Errorf("antigravityGatewayURL(8182) = %q", got)
	}
	if got := antigravityGatewayURLForProtocol(8182, "openai"); got != "http://127.0.0.1:8182" {
		t.Errorf("antigravityGatewayURLForProtocol(8182, openai) = %q", got)
	}
	if got := antigravityGatewayURLForProtocol(8182, "genai"); got != "http://127.0.0.1:8182/proxy/gemini-vertex" {
		t.Errorf("antigravityGatewayURLForProtocol(8182, genai) = %q", got)
	}
}

func TestAntigravityAdminSettingsPath(t *testing.T) {
	if got := antigravityAdminSettingsPath("darwin"); got != "/Library/Application Support/Antigravity/admin_settings.json" {
		t.Errorf("darwin path = %q", got)
	}
	if got := antigravityAdminSettingsPath("linux"); got != "/etc/antigravity/admin_settings.json" {
		t.Errorf("linux path = %q", got)
	}
	t.Setenv("ProgramData", `D:\ProgramData`)
	if got := antigravityAdminSettingsPath("windows"); !strings.Contains(got, "Antigravity") || !strings.HasSuffix(got, "admin_settings.json") {
		t.Errorf("windows path = %q", got)
	}
}

func TestBuildAntigravityAdminSettings_FreshAndMerge(t *testing.T) {
	// Fresh creation.
	out, err := buildAntigravityAdminSettings(nil, "http://127.0.0.1:8181/proxy/gemini-vertex")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("invalid output JSON: %v", err)
	}
	gw, ok := parsed["gateway"].(map[string]any)
	if !ok {
		t.Fatalf("missing gateway object: %v", parsed)
	}
	if gw["enabled"] != true || gw["url"] != "http://127.0.0.1:8181/proxy/gemini-vertex" || gw["apiKey"] != "candela-local" || gw["wireProtocol"] != "genai" {
		t.Errorf("unexpected gateway fields: %v", gw)
	}

	// Merge preserving existing fields (models, customHeaders).
	existing := []byte(`{
  "models": {"defaultModelId": "gemini-2.5-pro"},
  "gateway": {
    "enabled": false,
    "url": "http://127.0.0.1:8181/proxy/gemini-vertex",
    "customHeaders": {"X-Cost-Center": "eng"}
  }
}`)
	merged, err := buildAntigravityAdminSettings(existing, "http://127.0.0.1:8182/proxy/gemini-vertex")
	if err != nil {
		t.Fatalf("merge error: %v", err)
	}
	var mergedMap map[string]any
	if err := json.Unmarshal(merged, &mergedMap); err != nil {
		t.Fatalf("invalid merged JSON: %v", err)
	}
	if _, ok := mergedMap["models"]; !ok {
		t.Error("expected existing 'models' key to be preserved")
	}
	mergedGW := mergedMap["gateway"].(map[string]any)
	if mergedGW["url"] != "http://127.0.0.1:8182/proxy/gemini-vertex" {
		t.Errorf("expected updated url, got %v", mergedGW["url"])
	}
	if mergedGW["enabled"] != true {
		t.Errorf("expected enabled=true, got %v", mergedGW["enabled"])
	}
	if _, ok := mergedGW["customHeaders"]; !ok {
		t.Error("expected existing 'customHeaders' in gateway to be preserved")
	}

	// Invalid JSON and null root return error; empty object {} succeeds.
	if _, err := buildAntigravityAdminSettings([]byte("{not-json"), "http://127.0.0.1:8181/proxy/gemini-vertex"); err == nil {
		t.Error("expected error for invalid JSON")
	}
	if _, err := buildAntigravityAdminSettings([]byte("null\n"), "http://127.0.0.1:8181/proxy/gemini-vertex"); err == nil {
		t.Error("expected error for null JSON root")
	}
	if _, err := buildAntigravityAdminSettings([]byte("{}"), "http://127.0.0.1:8181/proxy/gemini-vertex"); err != nil {
		t.Errorf("unexpected error for empty object {}: %v", err)
	}

	// OpenAI protocol with explicit models list overwrites models.defaultModelId and models.list.
	withModels, err := buildAntigravityAdminSettingsWithOptions(nil, "http://127.0.0.1:8182", "openai", []string{"claude-opus-5.5", "gemini-4-neon"})
	if err != nil {
		t.Fatalf("withModels error: %v", err)
	}
	var withModelsMap map[string]any
	if err := json.Unmarshal(withModels, &withModelsMap); err != nil {
		t.Fatalf("invalid withModels JSON: %v", err)
	}
	gwOpenAI := withModelsMap["gateway"].(map[string]any)
	if gwOpenAI["wireProtocol"] != "openai" || gwOpenAI["url"] != "http://127.0.0.1:8182" {
		t.Errorf("unexpected openai gateway: %v", gwOpenAI)
	}
	modelsBlock, ok := withModelsMap["models"].(map[string]any)
	if !ok || modelsBlock["defaultModelId"] != "claude-opus-5.5" {
		t.Errorf("unexpected models block: %v", withModelsMap["models"])
	}
	modelList, ok := modelsBlock["list"].([]any)
	if !ok || len(modelList) != 2 {
		t.Errorf("unexpected models.list: %v", modelsBlock["list"])
	}
}

func TestURLMatchesLocalPort(t *testing.T) {
	cases := []struct {
		raw  string
		port int
		want bool
	}{
		{"http://127.0.0.1:8181/proxy/gemini-vertex", 8181, true},
		{"http://localhost:8182/proxy/gemini-vertex", 8182, true},
		{"http://127.0.0.1:8181/proxy/gemini-vertex", 8182, false},
		{"https://candela.example.com:8181/proxy/gemini-vertex", 8181, false},
		{"://bad-url", 8181, false},
	}
	for _, tc := range cases {
		if got := urlMatchesLocalPort(tc.raw, tc.port); got != tc.want {
			t.Errorf("urlMatchesLocalPort(%q, %d) = %v, want %v", tc.raw, tc.port, got, tc.want)
		}
	}
}

func startMockLocalProxy(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_local/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	_, portStr, _ := net.SplitHostPort(u.Host)
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}
	return port
}

func TestInspectAndDoctorAntigravity(t *testing.T) {
	// Clear env vars for isolated tests.
	t.Setenv("AGY_LLM_GATEWAY_URL", "")
	t.Setenv("AGY_LLM_GATEWAY_API_KEY", "")
	t.Setenv("AGY_LLM_GATEWAY_WIRE_PROTOCOL", "")

	port := startMockLocalProxy(t)
	cfg := &Config{Remote: "https://candela.example.com", Port: port}

	tmpDir := t.TempDir()
	adminPath := filepath.Join(tmpDir, "admin_settings.json")

	// 1. Unconfigured -> skip (or warn if agy is on PATH).
	st := inspectAntigravityStatus(port, cfg, adminPath)
	if st.AdminSettings.Exists {
		t.Error("expected AdminSettings.Exists=false")
	}
	if !st.ProxyRunning {
		t.Error("expected ProxyRunning=true against mock server")
	}

	// 2. Valid admin_settings.json matching mock proxy port -> pass.
	data, err := buildAntigravityAdminSettings(nil, antigravityGatewayURL(port))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adminPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	rep := &DoctorReport{}
	checkAntigravity(rep, port, cfg, adminPath)
	if len(rep.Checks) != 1 || rep.Checks[0].Status != "pass" {
		t.Fatalf("expected pass check, got %+v", rep.Checks)
	}

	// 3. Port mismatch in env var -> warn.
	t.Setenv("AGY_LLM_GATEWAY_URL", "http://127.0.0.1:9999/proxy/gemini-vertex")
	t.Setenv("AGY_LLM_GATEWAY_API_KEY", "candela-local")
	t.Setenv("AGY_LLM_GATEWAY_WIRE_PROTOCOL", "genai")
	repMismatch := &DoctorReport{}
	checkAntigravity(repMismatch, port, cfg, adminPath)
	if len(repMismatch.Checks) != 1 || repMismatch.Checks[0].Status != "warn" {
		t.Fatalf("expected warn on port mismatch, got %+v", repMismatch.Checks)
	}

	// 4. Configured while proxy is stopped -> warn about fail-closed (deterministic failing transport).
	t.Setenv("AGY_LLM_GATEWAY_URL", "")
	t.Setenv("AGY_LLM_GATEWAY_API_KEY", "")
	t.Setenv("AGY_LLM_GATEWAY_WIRE_PROTOCOL", "")
	prevClient := antigravityProbeClient
	antigravityProbeClient = &http.Client{Transport: failingRoundTripper{err: errors.New("connection refused")}}
	t.Cleanup(func() { antigravityProbeClient = prevClient })

	stoppedData, _ := buildAntigravityAdminSettings(nil, antigravityGatewayURL(port))
	_ = os.WriteFile(adminPath, stoppedData, 0o644)
	repStopped := &DoctorReport{}
	checkAntigravity(repStopped, port, cfg, adminPath)
	if len(repStopped.Checks) != 1 || repStopped.Checks[0].Status != "warn" || !strings.Contains(repStopped.Checks[0].Message, "fail closed") {
		t.Fatalf("expected fail-closed warning, got %+v", repStopped.Checks)
	}
	antigravityProbeClient = prevClient

	// 5. OpenAI wireProtocol in env vars targeting root port -> pass.
	emptyAdmin := filepath.Join(tmpDir, "missing_admin.json")
	t.Setenv("AGY_LLM_GATEWAY_URL", antigravityGatewayURLForProtocol(port, "openai"))
	t.Setenv("AGY_LLM_GATEWAY_API_KEY", "candela-local")
	t.Setenv("AGY_LLM_GATEWAY_WIRE_PROTOCOL", "openai")
	repOpenAI := &DoctorReport{}
	checkAntigravity(repOpenAI, port, cfg, emptyAdmin)
	if len(repOpenAI.Checks) != 1 || repOpenAI.Checks[0].Status != "pass" {
		t.Fatalf("expected pass for openai wireProtocol, got %+v", repOpenAI.Checks)
	}
	if !strings.Contains(repOpenAI.Checks[0].Detail, "wireProtocol: openai") {
		t.Errorf("expected detail to mention wireProtocol: openai, got %q", repOpenAI.Checks[0].Detail)
	}

	// 6. Invalid wireProtocol or path mismatch -> warn.
	t.Setenv("AGY_LLM_GATEWAY_URL", antigravityGatewayURLForProtocol(port, "genai"))
	t.Setenv("AGY_LLM_GATEWAY_WIRE_PROTOCOL", "openai")
	repPathMismatch := &DoctorReport{}
	checkAntigravity(repPathMismatch, port, cfg, emptyAdmin)
	if len(repPathMismatch.Checks) != 1 || repPathMismatch.Checks[0].Status != "warn" {
		t.Fatalf("expected warn on path/protocol mismatch, got %+v", repPathMismatch.Checks)
	}

	t.Setenv("AGY_LLM_GATEWAY_WIRE_PROTOCOL", "invalid")
	repInvalidProto := &DoctorReport{}
	checkAntigravity(repInvalidProto, port, cfg, emptyAdmin)
	if len(repInvalidProto.Checks) != 1 || repInvalidProto.Checks[0].Status != "warn" {
		t.Fatalf("expected warn on invalid protocol, got %+v", repInvalidProto.Checks)
	}
}

func TestDiscoverAntigravityModelsAndTiers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object": "list",
			"data": [
				{"id": "claude-opus-5.5", "owned_by": "anthropic"},
				{"id": "claude-sonnet-5.5", "owned_by": "anthropic"},
				{"id": "gemini-4-neon", "owned_by": "gemini-oai"},
				{"id": "gemini-4-carbon", "owned_by": "gemini-oai"},
				{"id": "gemini-helium", "owned_by": "gemini-oai"},
				{"id": "gemini-4-hydrogen", "owned_by": "gemini-oai"},
				{"id": "gemini-3.1-flash-lite", "owned_by": "gemini-oai"},
				{"id": "grok-4.6", "owned_by": "xai"}
			]
		}`))
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	_, portStr, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(portStr)

	genaiModels := discoverAntigravityModels(port, "genai")
	if len(genaiModels) != 5 {
		t.Fatalf("genaiModels = %v, want 5 gemini models", genaiModels)
	}
	foundHelium := false
	for _, m := range genaiModels {
		if m == "gemini-helium" {
			foundHelium = true
			break
		}
	}
	if !foundHelium {
		t.Errorf("expected gemini-helium in genaiModels, got %v", genaiModels)
	}

	openaiModels := discoverAntigravityModels(port, "openai")
	if len(openaiModels) != 8 {
		t.Fatalf("openaiModels = %v, want all 8 models", openaiModels)
	}

	pro, flash, flashLite := selectAntigravityTiers(openaiModels)
	if pro != "gemini-4-carbon" || flash != "gemini-helium" || flashLite != "gemini-3.1-flash-lite" {
		t.Errorf("tiers = (%q, %q, %q), want (gemini-4-carbon, gemini-helium, gemini-3.1-flash-lite)", pro, flash, flashLite)
	}

	// When gemini-helium is not in the list, flash falls back to gemini-4-hydrogen.
	_, fallbackFlash, _ := selectAntigravityTiers([]string{"gemini-4-carbon", "gemini-4-hydrogen", "gemini-3.1-flash-lite"})
	if fallbackFlash != "gemini-4-hydrogen" {
		t.Errorf("fallback flash = %q, want gemini-4-hydrogen", fallbackFlash)
	}

	// Default model lists include gemini-helium right after gemini-4-carbon.
	for _, proto := range []string{"genai", "openai"} {
		defs := defaultAntigravityModels(proto)
		if len(defs) < 4 || defs[1] != "gemini-4-carbon" || defs[2] != "gemini-helium" || defs[3] != "gemini-4-hydrogen" {
			t.Errorf("defaultAntigravityModels(%q) = %v, want gemini-helium right after gemini-4-carbon", proto, defs)
		}
	}

	if got := antigravityModelMaxOutputTokens("gemini-helium"); got != 0 {
		t.Errorf("antigravityModelMaxOutputTokens(gemini-helium) = %d, want 0 (native Gemini)", got)
	}

	// Unreachable port falls back cleanly.
	fallback := discoverAntigravityModels(1, "genai")
	if len(fallback) == 0 {
		t.Error("expected non-empty fallback model list")
	}
}

func TestFormatEnvExport_ShellQuoting(t *testing.T) {
	payload := `$(id),` + "`whoami`" + `,$HOME,a'b\c`

	posix := formatEnvExport(false, "AGY_LLM_GATEWAY_MODELS", payload)
	wantPOSIX := `export AGY_LLM_GATEWAY_MODELS='$(id),` + "`whoami`" + `,$HOME,a'\''b\c'`
	if posix != wantPOSIX {
		t.Errorf("POSIX export:\n got:  %s\n want: %s", posix, wantPOSIX)
	}

	fish := formatEnvExport(true, "AGY_LLM_GATEWAY_MODELS", payload)
	wantFish := `set -gx AGY_LLM_GATEWAY_MODELS '$(id),` + "`whoami`" + `,$HOME,a\'b\\c'`
	if fish != wantFish {
		t.Errorf("Fish export:\n got:  %s\n want: %s", fish, wantFish)
	}
}

func TestFormatSetupPrintCommand(t *testing.T) {
	cmd := formatSetupPrintCommand([]string{
		"--protocol", "openai",
		"--port", "8182",
		"--models", "claude-opus-5.5,gemini-4-neon",
		"--path", "/tmp/my dir/admin_settings.json",
		"--dry-run",
	})
	want := "candela antigravity setup --protocol openai --port 8182 --models claude-opus-5.5,gemini-4-neon --path '/tmp/my dir/admin_settings.json' --print"
	if cmd != want {
		t.Errorf("formatSetupPrintCommand:\n got:  %s\n want: %s", cmd, want)
	}
}

func TestCheckAntigravity_EmptyURLAndInvalidOrUnreadableAdminSettings(t *testing.T) {
	t.Setenv("AGY_LLM_GATEWAY_URL", "")
	t.Setenv("AGY_LLM_GATEWAY_API_KEY", "")
	t.Setenv("AGY_LLM_GATEWAY_WIRE_PROTOCOL", "")

	port := startMockLocalProxy(t)
	cfg := &Config{Remote: "https://candela.example.com", Port: port}
	tmpDir := t.TempDir()

	// 1. Enabled admin_settings.json with empty URL -> warn about empty url.
	emptyURLPath := filepath.Join(tmpDir, "empty_url.json")
	_ = os.WriteFile(emptyURLPath, []byte(`{"gateway":{"enabled":true,"url":"","apiKey":"candela-local","wireProtocol":"genai"}}`), 0o644)
	repEmpty := &DoctorReport{}
	checkAntigravity(repEmpty, port, cfg, emptyURLPath)
	if len(repEmpty.Checks) != 1 || repEmpty.Checks[0].Status != "warn" || !strings.Contains(repEmpty.Checks[0].Message, "gateway.url is empty") {
		t.Fatalf("expected empty gateway.url warning, got %+v", repEmpty.Checks)
	}

	// 2. Disabled admin_settings.json with empty URL -> exempt from empty URL error.
	disabledPath := filepath.Join(tmpDir, "disabled.json")
	_ = os.WriteFile(disabledPath, []byte(`{"gateway":{"enabled":false,"url":""}}`), 0o644)
	stDisabled := inspectAntigravityStatus(port, cfg, disabledPath)
	for _, issue := range stDisabled.Issues {
		if strings.Contains(issue, "gateway.url is empty") {
			t.Errorf("disabled gateway should not report empty URL issue, got %q", issue)
		}
	}

	// 3. Invalid JSON in admin_settings.json with no env vars -> doctor warns about invalid JSON.
	badJSONPath := filepath.Join(tmpDir, "bad.json")
	_ = os.WriteFile(badJSONPath, []byte("{broken"), 0o644)
	repBad := &DoctorReport{}
	checkAntigravity(repBad, port, cfg, badJSONPath)
	if len(repBad.Checks) != 1 || repBad.Checks[0].Status != "warn" || !strings.Contains(repBad.Checks[0].Message, "invalid JSON") {
		t.Fatalf("expected invalid JSON warning in doctor, got %+v", repBad.Checks)
	}

	// 4. Unreadable admin_settings.json (directory path) with no env vars -> doctor warns about read error.
	unreadableDir := filepath.Join(tmpDir, "dir_as_file")
	_ = os.Mkdir(unreadableDir, 0o755)
	repUnreadable := &DoctorReport{}
	checkAntigravity(repUnreadable, port, cfg, unreadableDir)
	if len(repUnreadable.Checks) != 1 || repUnreadable.Checks[0].Status != "warn" || !strings.Contains(repUnreadable.Checks[0].Message, "cannot be read") {
		t.Fatalf("expected unreadable warning in doctor, got %+v", repUnreadable.Checks)
	}
}

func TestRegisterAntigravityTelemetryStubs(t *testing.T) {
	mux := http.NewServeMux()
	registerAntigravityTelemetryStubs(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, path := range []string{"/v1beta:recordMetrics", "/v1beta1:recordMetrics"} {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(`{"events":[]}`))
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("POST %s status = %d, want 200", path, resp.StatusCode)
		}
	}
}

func TestAntigravityModelMaxOutputTokens(t *testing.T) {
	out, err := buildAntigravityAdminSettingsWithOptions(
		nil,
		"http://127.0.0.1:8182",
		"openai",
		[]string{"gemini-4-neon", "claude-opus-5.5", "grok-4.6", "deepseek-v3.2-maas"},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed struct {
		Models struct {
			List []map[string]any `json:"list"`
		} `json:"models"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if len(parsed.Models.List) != 4 {
		t.Fatalf("len(list) = %d, want 4", len(parsed.Models.List))
	}
	if _, has := parsed.Models.List[0]["maxOutputTokens"]; has {
		t.Errorf("gemini-4-neon should omit maxOutputTokens, got %v", parsed.Models.List[0])
	}
	if _, has := parsed.Models.List[1]["maxOutputTokens"]; has {
		t.Errorf("claude-opus-5.5 should omit maxOutputTokens, got %v", parsed.Models.List[1])
	}
	if got := parsed.Models.List[2]["maxOutputTokens"]; got != float64(16384) {
		t.Errorf("grok-4.6 maxOutputTokens = %v, want 16384", got)
	}
	if got := parsed.Models.List[3]["maxOutputTokens"]; got != float64(16384) {
		t.Errorf("deepseek-v3.2-maas maxOutputTokens = %v, want 16384", got)
	}
}
