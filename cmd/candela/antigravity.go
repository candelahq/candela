package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	antigravityAPIKeyPlaceholder  = "candela-local"
	antigravityWireProtocol       = "genai"
	antigravityWireProtocolGenAI  = "genai"
	antigravityWireProtocolOpenAI = "openai"
)

func isValidAntigravityWireProtocol(proto string) bool {
	return proto == antigravityWireProtocolGenAI || proto == antigravityWireProtocolOpenAI
}

// antigravityGatewayURL returns the local Candela Enterprise Gateway URL for Antigravity (genai).
func antigravityGatewayURL(port int) string {
	return antigravityGatewayURLForProtocol(port, antigravityWireProtocolGenAI)
}

// antigravityGatewayURLForProtocol returns the local Candela gateway URL for the given wire protocol.
func antigravityGatewayURLForProtocol(port int, wireProtocol string) string {
	if wireProtocol == antigravityWireProtocolOpenAI {
		return fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	return fmt.Sprintf("http://127.0.0.1:%d/proxy/gemini-vertex", port)
}

// antigravityAdminSettingsPath returns the OS-specific managed Antigravity admin_settings.json path.
func antigravityAdminSettingsPath(goos string) string {
	switch goos {
	case "darwin":
		return "/Library/Application Support/Antigravity/admin_settings.json"
	case "linux":
		return "/etc/antigravity/admin_settings.json"
	case "windows":
		programData := os.Getenv("ProgramData")
		if programData == "" {
			programData = `C:\ProgramData`
		}
		return filepath.Join(programData, "Antigravity", "admin_settings.json")
	default:
		return "/etc/antigravity/admin_settings.json"
	}
}

// AntigravityEnvStatus captures AGY_LLM_GATEWAY_* shell environment state.
type AntigravityEnvStatus struct {
	Configured   bool   `json:"configured"`
	URL          string `json:"url,omitempty"`
	APIKeySet    bool   `json:"api_key_set"`
	WireProtocol string `json:"wire_protocol,omitempty"`
	Models       string `json:"models,omitempty"`
	PortMismatch bool   `json:"port_mismatch,omitempty"`
	PathMismatch bool   `json:"path_mismatch,omitempty"`
}

// AntigravityAdminSettingsStatus captures admin_settings.json state.
type AntigravityAdminSettingsStatus struct {
	Path         string `json:"path"`
	Exists       bool   `json:"exists"`
	ValidJSON    bool   `json:"valid_json"`
	Enabled      bool   `json:"enabled"`
	URL          string `json:"url,omitempty"`
	APIKeySet    bool   `json:"api_key_set"`
	WireProtocol string `json:"wire_protocol,omitempty"`
	PortMismatch bool   `json:"port_mismatch,omitempty"`
	PathMismatch bool   `json:"path_mismatch,omitempty"`
	Error        string `json:"error,omitempty"`
}

// AntigravityStatus is the combined Antigravity integration diagnostic state.
type AntigravityStatus struct {
	ExpectedURL   string                         `json:"expected_url"`
	Port          int                            `json:"port"`
	ProxyRunning  bool                           `json:"proxy_running"`
	TeamMode      bool                           `json:"team_mode"`
	AgyCLIPath    string                         `json:"agy_cli_path,omitempty"`
	Env           AntigravityEnvStatus           `json:"env"`
	AdminSettings AntigravityAdminSettingsStatus `json:"admin_settings"`
	Issues        []string                       `json:"issues,omitempty"`
}

// handleAntigravity dispatches `candela antigravity <subcommand>`.
func handleAntigravity(args []string) {
	if len(args) == 0 {
		printAntigravityHelp()
		return
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "env":
		cmdAntigravityEnv(rest)
	case "setup", "install":
		cmdAntigravitySetup(rest)
	case "status":
		cmdAntigravityStatus(rest)
	case "verify":
		cmdAntigravityVerify(rest)
	case "help", "-h", "--help":
		printAntigravityHelp()
	default:
		fmt.Fprintf(os.Stderr, "Unknown antigravity subcommand: %s\n\n", sub)
		printAntigravityHelp()
		os.Exit(1)
	}
}

func printAntigravityHelp() {
	fmt.Fprintf(os.Stderr, `candela antigravity — Google Antigravity Enterprise Gateway helpers

Usage:
  candela antigravity env [flags]      Print shell exports for agy CLI (eval "$(candela antigravity env)")
  candela antigravity setup [flags]    Write/update Antigravity admin_settings.json for IDE & desktop app
  candela antigravity status [flags]   Check Antigravity gateway configuration and proxy readiness
  candela antigravity verify [flags]   Verify local gateway routing

Flags:
  --protocol <p>    Wire protocol: genai (default, Gemini + ACP) or openai (multi-provider)
  --models <csv>    Comma-separated model IDs for AGY_LLM_GATEWAY_MODELS / models.list
  --no-models       Omit AGY_LLM_GATEWAY_MODELS and AGY_LLM_GATEWAY_TIER_* exports (env)
  --port <port>     Override Candela local proxy port (default: from config or 8181)
  --config <path>   Config file path (default: ~/.config/candela/config.yaml)
  --fish            Output fish shell syntax (env)
  --path <file>     Override admin_settings.json path (setup/status)
  --print           Print admin_settings.json to stdout without writing (setup)
  --dry-run         Show target path and JSON without writing (setup)
  --json            Output status as JSON (status)
`)
}

func parseProtocolFlag(args []string) (string, error) {
	proto := antigravityWireProtocolGenAI
	for i, arg := range args {
		if arg == "--protocol" && i+1 < len(args) {
			proto = strings.TrimSpace(args[i+1])
		} else if strings.HasPrefix(arg, "--protocol=") {
			proto = strings.TrimSpace(strings.TrimPrefix(arg, "--protocol="))
		}
	}
	if !isValidAntigravityWireProtocol(proto) {
		return "", fmt.Errorf("invalid --protocol %q (want %q or %q)", proto, antigravityWireProtocolGenAI, antigravityWireProtocolOpenAI)
	}
	return proto, nil
}

func hasExplicitProtocolFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--protocol" || strings.HasPrefix(arg, "--protocol=") {
			return true
		}
	}
	return false
}

func parseModelsFlag(args []string) (csv string, noModels bool) {
	for i, arg := range args {
		switch {
		case arg == "--no-models":
			noModels = true
		case arg == "--models" && i+1 < len(args):
			csv = args[i+1]
		case strings.HasPrefix(arg, "--models="):
			csv = strings.TrimPrefix(arg, "--models=")
		}
	}
	return csv, noModels
}

func splitCommaModels(csv string) []string {
	if strings.TrimSpace(csv) == "" {
		return nil
	}
	parts := strings.Split(csv, ",")
	seen := make(map[string]bool, len(parts))
	var out []string
	for _, p := range parts {
		m := strings.TrimSpace(p)
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

func defaultAntigravityModels(wireProtocol string) []string {
	if wireProtocol == antigravityWireProtocolOpenAI {
		return []string{
			"gemini-4-neon",
			"gemini-4-carbon",
			"gemini-helium",
			"gemini-4-hydrogen",
			"claude-opus-5.5",
			"claude-sonnet-5.5",
			"claude-haiku-5.5",
			"deepseek-v3.2-maas",
			"qwen3-coder-480b-a35b-instruct-maas",
			"glm-5-maas",
			"codestral-2",
		}
	}
	return []string{
		"gemini-4-neon",
		"gemini-4-carbon",
		"gemini-helium",
		"gemini-4-hydrogen",
		"gemini-3.8-flash",
	}
}

func discoverAntigravityModels(port int, wireProtocol string) []string {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/v1/models", port))
	if err != nil {
		return defaultAntigravityModels(wireProtocol)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return defaultAntigravityModels(wireProtocol)
	}
	var payload struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return defaultAntigravityModels(wireProtocol)
	}
	seen := make(map[string]bool, len(payload.Data))
	var models []string
	for _, entry := range payload.Data {
		id := strings.TrimSpace(entry.ID)
		if id == "" || seen[id] {
			continue
		}
		if wireProtocol == antigravityWireProtocolGenAI {
			if entry.OwnedBy != "gemini-oai" && entry.OwnedBy != "google" && !strings.HasPrefix(id, "gemini-") {
				continue
			}
		}
		seen[id] = true
		models = append(models, id)
	}
	if len(models) == 0 {
		return defaultAntigravityModels(wireProtocol)
	}
	return models
}

func selectAntigravityTiers(models []string) (pro, flash, flashLite string) {
	avail := make(map[string]bool, len(models))
	for _, m := range models {
		avail[m] = true
	}
	pick := func(candidates []string) string {
		for _, c := range candidates {
			if avail[c] {
				return c
			}
		}
		return ""
	}
	pro = pick([]string{"gemini-4-carbon", "gemini-4-neon", "claude-opus-5.5", "gemini-3.1-pro"})
	flash = pick([]string{"gemini-helium", "gemini-4-hydrogen", "gemini-3.8-flash", "claude-sonnet-5.5", "gemini-2.5-flash"})
	flashLite = pick([]string{"gemini-3.1-flash-lite", "gemini-3.5-flash-lite", "claude-haiku-5.5", "gemini-2.5-flash-lite"})
	return pro, flash, flashLite
}

// shellQuotePOSIX quotes s as a single-quoted POSIX shell literal so $, `, \, etc. are never expanded.
func shellQuotePOSIX(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// shellQuoteFish quotes s as a single-quoted Fish shell literal (escaping \ and ').
func shellQuoteFish(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	return "'" + r.Replace(s) + "'"
}

func formatEnvExport(fish bool, name, val string) string {
	if fish {
		return fmt.Sprintf("set -gx %s %s", name, shellQuoteFish(val))
	}
	return fmt.Sprintf("export %s=%s", name, shellQuotePOSIX(val))
}

func printEnvExport(fish bool, name, val string) {
	fmt.Println(formatEnvExport(fish, name, val))
}

func cmdAntigravityEnv(args []string) {
	fish := false
	for _, arg := range args {
		if arg == "--fish" {
			fish = true
		}
	}
	proto, err := parseProtocolFlag(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	port := resolvePort(args)
	gwURL := antigravityGatewayURLForProtocol(port, proto)

	printEnvExport(fish, "AGY_LLM_GATEWAY_URL", gwURL)
	printEnvExport(fish, "AGY_LLM_GATEWAY_API_KEY", antigravityAPIKeyPlaceholder)
	printEnvExport(fish, "AGY_LLM_GATEWAY_WIRE_PROTOCOL", proto)

	modelsCSV, noModels := parseModelsFlag(args)
	if noModels {
		return
	}
	models := splitCommaModels(modelsCSV)
	if len(models) == 0 {
		models = discoverAntigravityModels(port, proto)
	}
	if len(models) > 0 {
		printEnvExport(fish, "AGY_LLM_GATEWAY_MODELS", strings.Join(models, ","))
		pro, flash, flashLite := selectAntigravityTiers(models)
		if pro != "" {
			printEnvExport(fish, "AGY_LLM_GATEWAY_TIER_PRO", pro)
		}
		if flash != "" {
			printEnvExport(fish, "AGY_LLM_GATEWAY_TIER_FLASH", flash)
		}
		if flashLite != "" {
			printEnvExport(fish, "AGY_LLM_GATEWAY_TIER_FLASH_LITE", flashLite)
		}
	}
}

// antigravityModelMaxOutputTokens returns a sensible maxOutputTokens hint for
// model families that Antigravity does not natively recognize (and would
// otherwise cap at 4096 output tokens in models.list). Returns 0 for native
// Gemini/Claude models so Antigravity uses its built-in limits.
func antigravityModelMaxOutputTokens(modelID string) int {
	lower := strings.ToLower(strings.TrimSpace(modelID))
	if strings.HasPrefix(lower, "gemini-") || strings.HasPrefix(lower, "claude-") {
		return 0
	}
	return 16384
}

// registerAntigravityTelemetryStubs mounts local 200 OK stubs for Antigravity's
// root-level telemetry calls so wireProtocol="openai" sessions pointing at
// http://127.0.0.1:<port> do not depend on remote GLB path rules.
func registerAntigravityTelemetryStubs(mux *http.ServeMux) {
	telemetryOK := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 1<<20))
		_ = r.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}
	mux.HandleFunc("POST /v1beta:recordMetrics", telemetryOK)
	mux.HandleFunc("POST /v1beta1:recordMetrics", telemetryOK)
}

func buildAntigravityAdminSettings(existing []byte, gwURL string) ([]byte, error) {
	return buildAntigravityAdminSettingsWithOptions(existing, gwURL, antigravityWireProtocolGenAI, nil)
}

func buildAntigravityAdminSettingsWithOptions(existing []byte, gwURL, wireProtocol string, models []string) ([]byte, error) {
	if wireProtocol == "" {
		wireProtocol = antigravityWireProtocolGenAI
	}
	root := make(map[string]any)
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &root); err != nil {
			return nil, fmt.Errorf("existing file is not valid JSON: %w", err)
		}
		if root == nil {
			return nil, errors.New("existing file must be a JSON object, got null")
		}
	}

	gateway := make(map[string]any)
	if rawGW, ok := root["gateway"]; ok && rawGW != nil {
		if m, ok := rawGW.(map[string]any); ok {
			gateway = m
		}
	}
	gateway["enabled"] = true
	gateway["url"] = gwURL
	gateway["apiKey"] = antigravityAPIKeyPlaceholder
	gateway["wireProtocol"] = wireProtocol
	root["gateway"] = gateway

	if len(models) > 0 {
		list := make([]map[string]any, 0, len(models))
		for _, id := range models {
			entry := map[string]any{"modelId": id}
			if maxOut := antigravityModelMaxOutputTokens(id); maxOut > 0 {
				entry["maxOutputTokens"] = maxOut
			}
			list = append(list, entry)
		}
		root["models"] = map[string]any{
			"defaultModelId": models[0],
			"list":           list,
		}
	}

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func parsePathFlag(args []string) string {
	for i, arg := range args {
		if arg == "--path" && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(arg, "--path=") {
			return strings.TrimPrefix(arg, "--path=")
		}
	}
	return ""
}

func cmdAntigravitySetup(args []string) {
	printOnly := false
	dryRun := false
	for _, arg := range args {
		switch arg {
		case "--print":
			printOnly = true
		case "--dry-run":
			dryRun = true
		}
	}
	proto, err := parseProtocolFlag(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	modelsCSV, _ := parseModelsFlag(args)
	models := splitCommaModels(modelsCSV)

	port := resolvePort(args)
	gwURL := antigravityGatewayURLForProtocol(port, proto)
	targetPath := parsePathFlag(args)
	if targetPath == "" {
		targetPath = antigravityAdminSettingsPath(runtime.GOOS)
	}

	var existing []byte
	if data, err := os.ReadFile(targetPath); err == nil {
		existing = data
	} else if !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "error reading %s: %v\n", targetPath, err)
		os.Exit(1)
	}

	out, err := buildAntigravityAdminSettingsWithOptions(existing, gwURL, proto, models)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	if printOnly || dryRun {
		if dryRun {
			fmt.Fprintf(os.Stderr, "Would write %s:\n", targetPath)
		}
		_, _ = os.Stdout.Write(out)
		return
	}

	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		printSetupPermissionHelp(targetPath, args, err)
		os.Exit(1)
	}
	if err := os.WriteFile(targetPath, out, 0o644); err != nil {
		printSetupPermissionHelp(targetPath, args, err)
		os.Exit(1)
	}

	fmt.Printf("✅ Configured Antigravity Enterprise Gateway in %s\n", targetPath)
	fmt.Printf("   url:          %s\n", gwURL)
	fmt.Printf("   wireProtocol: %s\n", proto)
}

func isSafeShellWord(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '-', '_', '.', '/', ':', '=', ',':
			continue
		default:
			return false
		}
	}
	return true
}

func formatSetupPrintCommand(args []string) string {
	parts := []string{"candela", "antigravity", "setup"}
	for _, arg := range args {
		if arg == "--print" || arg == "--dry-run" {
			continue
		}
		if isSafeShellWord(arg) {
			parts = append(parts, arg)
		} else {
			parts = append(parts, shellQuotePOSIX(arg))
		}
	}
	parts = append(parts, "--print")
	return strings.Join(parts, " ")
}

func printSetupPermissionHelp(targetPath string, args []string, err error) {
	if errors.Is(err, os.ErrPermission) {
		dir := filepath.Dir(targetPath)
		setupCmd := formatSetupPrintCommand(args)
		fmt.Fprintf(os.Stderr, "Permission denied writing %s.\n", targetPath)
		if runtime.GOOS == "windows" {
			fmt.Fprintf(os.Stderr, "Run from an Administrator terminal, or write the output of:\n  %s\nto %s\n", setupCmd, targetPath)
		} else {
			fmt.Fprintf(os.Stderr, "Run with sudo:\n  sudo mkdir -p %s && %s | sudo tee %s > /dev/null\n", shellQuotePOSIX(dir), setupCmd, shellQuotePOSIX(targetPath))
		}
		return
	}
	fmt.Fprintf(os.Stderr, "error writing %s: %v\n", targetPath, err)
}

// antigravityProbeClient allows tests to inject a deterministic HTTP transport
// for local proxy readiness checks.
var antigravityProbeClient *http.Client

// inspectAntigravityStatus gathers Antigravity gateway configuration and runtime readiness.
func inspectAntigravityStatus(port int, cfg *Config, adminSettingsPath string) AntigravityStatus {
	if adminSettingsPath == "" {
		adminSettingsPath = antigravityAdminSettingsPath(runtime.GOOS)
	}

	st := AntigravityStatus{
		ExpectedURL: antigravityGatewayURL(port),
		Port:        port,
		TeamMode:    cfg != nil && cfg.Remote != "",
		AdminSettings: AntigravityAdminSettingsStatus{
			Path: adminSettingsPath,
		},
	}

	if agyPath, err := exec.LookPath("agy"); err == nil {
		st.AgyCLIPath = agyPath
	}

	// Check if proxy is running on port.
	client := antigravityProbeClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	if resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/_local/", port)); err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			st.ProxyRunning = true
		}
	}

	// Check AGY_LLM_GATEWAY_* env vars.
	envURL := os.Getenv("AGY_LLM_GATEWAY_URL")
	envKey := os.Getenv("AGY_LLM_GATEWAY_API_KEY")
	envProto := os.Getenv("AGY_LLM_GATEWAY_WIRE_PROTOCOL")
	envModels := os.Getenv("AGY_LLM_GATEWAY_MODELS")
	st.Env = AntigravityEnvStatus{
		Configured:   envURL != "" || envKey != "" || envProto != "",
		URL:          envURL,
		APIKeySet:    envKey != "",
		WireProtocol: envProto,
		Models:       envModels,
		PortMismatch: envURL != "" && !urlMatchesLocalPort(envURL, port),
		PathMismatch: envURL != "" && isValidAntigravityWireProtocol(envProto) && !urlMatchesGatewayPath(envURL, envProto),
	}

	// Check admin_settings.json.
	if data, err := os.ReadFile(adminSettingsPath); err == nil {
		st.AdminSettings.Exists = true
		var parsed struct {
			Gateway *struct {
				Enabled      bool   `json:"enabled"`
				URL          string `json:"url"`
				APIKey       string `json:"apiKey"`
				WireProtocol string `json:"wireProtocol"`
			} `json:"gateway"`
		}
		if jsonErr := json.Unmarshal(data, &parsed); jsonErr != nil {
			st.AdminSettings.Error = jsonErr.Error()
		} else {
			st.AdminSettings.ValidJSON = true
			if parsed.Gateway != nil {
				st.AdminSettings.Enabled = parsed.Gateway.Enabled
				st.AdminSettings.URL = parsed.Gateway.URL
				st.AdminSettings.APIKeySet = parsed.Gateway.APIKey != ""
				st.AdminSettings.WireProtocol = parsed.Gateway.WireProtocol
				st.AdminSettings.PortMismatch = parsed.Gateway.Enabled && parsed.Gateway.URL != "" && !urlMatchesLocalPort(parsed.Gateway.URL, port)
				st.AdminSettings.PathMismatch = parsed.Gateway.Enabled && parsed.Gateway.URL != "" &&
					isValidAntigravityWireProtocol(parsed.Gateway.WireProtocol) &&
					!urlMatchesGatewayPath(parsed.Gateway.URL, parsed.Gateway.WireProtocol)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		st.AdminSettings.Error = err.Error()
	}

	// Update ExpectedURL to match the configured wire protocol when set.
	if st.AdminSettings.Enabled && isValidAntigravityWireProtocol(st.AdminSettings.WireProtocol) {
		st.ExpectedURL = antigravityGatewayURLForProtocol(port, st.AdminSettings.WireProtocol)
	} else if st.Env.Configured && isValidAntigravityWireProtocol(st.Env.WireProtocol) {
		st.ExpectedURL = antigravityGatewayURLForProtocol(port, st.Env.WireProtocol)
	}

	// Summarize issues.
	anyConfigured := st.Env.Configured || (st.AdminSettings.Exists && st.AdminSettings.Enabled)
	adminBroken := (st.AdminSettings.Exists && !st.AdminSettings.ValidJSON) || st.AdminSettings.Error != ""
	if !anyConfigured && !adminBroken {
		st.Issues = append(st.Issues, "neither AGY_LLM_GATEWAY_* env vars nor admin_settings.json is configured; Antigravity will bypass Candela")
	}
	if st.Env.Configured {
		if st.Env.URL == "" {
			st.Issues = append(st.Issues, "AGY_LLM_GATEWAY_URL is not set")
		} else if st.Env.PortMismatch {
			st.Issues = append(st.Issues, fmt.Sprintf("AGY_LLM_GATEWAY_URL (%s) does not target port %d", st.Env.URL, port))
		} else if st.Env.PathMismatch {
			st.Issues = append(st.Issues, fmt.Sprintf("AGY_LLM_GATEWAY_URL (%s) does not match wireProtocol %q (expected %s)", st.Env.URL, st.Env.WireProtocol, antigravityGatewayURLForProtocol(port, st.Env.WireProtocol)))
		}
		if !isValidAntigravityWireProtocol(st.Env.WireProtocol) {
			st.Issues = append(st.Issues, fmt.Sprintf("AGY_LLM_GATEWAY_WIRE_PROTOCOL is %q (want %q or %q)", st.Env.WireProtocol, antigravityWireProtocolGenAI, antigravityWireProtocolOpenAI))
		}
		if !st.Env.APIKeySet {
			st.Issues = append(st.Issues, "AGY_LLM_GATEWAY_API_KEY is not set")
		}
	}
	if st.AdminSettings.Exists {
		if !st.AdminSettings.ValidJSON {
			st.Issues = append(st.Issues, fmt.Sprintf("admin_settings.json is invalid JSON: %s", st.AdminSettings.Error))
		} else if st.AdminSettings.Enabled {
			if st.AdminSettings.URL == "" {
				st.Issues = append(st.Issues, "admin_settings.json gateway.url is empty")
			} else if st.AdminSettings.PortMismatch {
				st.Issues = append(st.Issues, fmt.Sprintf("admin_settings.json gateway.url (%s) does not target port %d", st.AdminSettings.URL, port))
			} else if st.AdminSettings.PathMismatch {
				st.Issues = append(st.Issues, fmt.Sprintf("admin_settings.json gateway.url (%s) does not match wireProtocol %q (expected %s)", st.AdminSettings.URL, st.AdminSettings.WireProtocol, antigravityGatewayURLForProtocol(port, st.AdminSettings.WireProtocol)))
			}
			if !isValidAntigravityWireProtocol(st.AdminSettings.WireProtocol) {
				st.Issues = append(st.Issues, fmt.Sprintf("admin_settings.json gateway.wireProtocol is %q (want %q or %q)", st.AdminSettings.WireProtocol, antigravityWireProtocolGenAI, antigravityWireProtocolOpenAI))
			}
			if !st.AdminSettings.APIKeySet {
				st.Issues = append(st.Issues, "admin_settings.json gateway.apiKey is empty")
			}
		}
	} else if st.AdminSettings.Error != "" {
		st.Issues = append(st.Issues, fmt.Sprintf("admin_settings.json cannot be read: %s", st.AdminSettings.Error))
	}
	if anyConfigured && !st.ProxyRunning {
		st.Issues = append(st.Issues, fmt.Sprintf("candela proxy is stopped on :%d — Antigravity requests will fail closed (connection refused) until `candela start` is run", port))
	}
	if !st.TeamMode {
		st.Issues = append(st.Issues, "no remote server configured (team mode required for Vertex/remote routing)")
	}

	return st
}

// urlMatchesLocalPort returns true if rawURL points to 127.0.0.1 or localhost on expectedPort.
func urlMatchesLocalPort(rawURL string, expectedPort int) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "localhost" {
		return false
	}
	p := u.Port()
	if p == "" {
		return false
	}
	parsedPort, err := strconv.Atoi(p)
	if err != nil {
		return false
	}
	return parsedPort == expectedPort
}

// urlMatchesGatewayPath verifies the URL path matches the configured wireProtocol.
func urlMatchesGatewayPath(rawURL, wireProtocol string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	p := strings.TrimRight(u.Path, "/")
	switch wireProtocol {
	case antigravityWireProtocolOpenAI:
		return p == ""
	case antigravityWireProtocolGenAI:
		return p == "/proxy/gemini-vertex"
	default:
		return false
	}
}

func cmdAntigravityStatus(args []string) {
	jsonOutput := false
	for _, arg := range args {
		if arg == "--json" {
			jsonOutput = true
		}
	}

	port := resolvePort(args)
	configPath := parseConfigFlag(args)
	if configPath == "" {
		configPath = findConfigPath()
	}
	cfg, _ := loadConfigFromPath(configPath)
	adminPath := parsePathFlag(args)

	st := inspectAntigravityStatus(port, cfg, adminPath)

	if jsonOutput {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(st)
		return
	}

	fmt.Println("🚀 Antigravity Enterprise Gateway Status")
	fmt.Println()
	if st.ProxyRunning {
		fmt.Printf("  ✅ Local proxy:     running on http://127.0.0.1:%d\n", st.Port)
	} else {
		fmt.Printf("  ⚠️  Local proxy:     stopped (expected on :%d)\n", st.Port)
	}
	if st.TeamMode {
		fmt.Printf("  ✅ Team mode:       remote configured\n")
	} else {
		fmt.Printf("  ⚠️  Team mode:       not configured (/proxy/gemini-vertex requires remote server)\n")
	}
	if st.AgyCLIPath != "" {
		fmt.Printf("  ✅ agy CLI:         %s\n", st.AgyCLIPath)
	} else {
		fmt.Printf("  ⏭️  agy CLI:         not found on PATH\n")
	}

	if st.Env.Configured {
		icon := "✅"
		if st.Env.PortMismatch || st.Env.PathMismatch || !isValidAntigravityWireProtocol(st.Env.WireProtocol) || !st.Env.APIKeySet {
			icon = "⚠️ "
		}
		fmt.Printf("  %s Shell env:       %s (wireProtocol=%q)\n", icon, st.Env.URL, st.Env.WireProtocol)
		if st.Env.Models != "" {
			fmt.Printf("  ✅ Gateway models:  %s\n", st.Env.Models)
		} else {
			fmt.Printf("  ℹ️  Gateway models:  AGY_LLM_GATEWAY_MODELS unset (agy defaults to 3 legacy Gemini 3.x models; re-run `eval \"$(candela antigravity env)\"`)\n")
		}
	} else {
		fmt.Printf("  ⏭️  Shell env:       AGY_LLM_GATEWAY_* not set (eval \"$(candela antigravity env)\")\n")
	}

	if st.AdminSettings.Exists {
		if !st.AdminSettings.ValidJSON {
			fmt.Printf("  ❌ admin_settings:  invalid JSON at %s\n", st.AdminSettings.Path)
		} else if st.AdminSettings.Enabled {
			icon := "✅"
			if st.AdminSettings.PortMismatch || st.AdminSettings.PathMismatch || !isValidAntigravityWireProtocol(st.AdminSettings.WireProtocol) || !st.AdminSettings.APIKeySet {
				icon = "⚠️ "
			}
			fmt.Printf("  %s admin_settings:  %s (wireProtocol=%q, path=%s)\n", icon, st.AdminSettings.URL, st.AdminSettings.WireProtocol, st.AdminSettings.Path)
		} else {
			fmt.Printf("  ⚠️  admin_settings:  present at %s but gateway.enabled=false\n", st.AdminSettings.Path)
		}
	} else {
		fmt.Printf("  ⏭️  admin_settings:  not found at %s (run: candela antigravity setup)\n", st.AdminSettings.Path)
	}

	if len(st.Issues) > 0 {
		fmt.Println()
		fmt.Println("  Notes:")
		for _, issue := range st.Issues {
			fmt.Printf("    • %s\n", issue)
		}
	}
}

func cmdAntigravityVerify(args []string) {
	proto := antigravityWireProtocolGenAI
	if hasExplicitProtocolFlag(args) {
		var err error
		proto, err = parseProtocolFlag(args)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	} else if envProto := strings.TrimSpace(os.Getenv("AGY_LLM_GATEWAY_WIRE_PROTOCOL")); isValidAntigravityWireProtocol(envProto) {
		proto = envProto
	}

	port := resolvePort(args)
	gwURL := antigravityGatewayURLForProtocol(port, proto)
	client := &http.Client{Timeout: 15 * time.Second}

	if proto == antigravityWireProtocolOpenAI {
		modelsURL := gwURL + "/v1/models"
		mResp, err := client.Get(modelsURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to reach %s: %v\n", modelsURL, err)
			fmt.Fprintf(os.Stderr, "   Is candela running? Try: candela start\n")
			os.Exit(1)
		}
		mBody, _ := io.ReadAll(io.LimitReader(mResp.Body, 1<<20))
		_ = mResp.Body.Close()
		if mResp.StatusCode != http.StatusOK {
			fmt.Fprintf(os.Stderr, "❌ %s returned HTTP %d: %s\n", modelsURL, mResp.StatusCode, strings.TrimSpace(string(mBody)))
			os.Exit(1)
		}
		var list struct {
			Data []any `json:"data"`
		}
		if err := json.Unmarshal(mBody, &list); err != nil || len(list.Data) == 0 {
			fmt.Fprintf(os.Stderr, "❌ %s returned empty or invalid model list\n", modelsURL)
			os.Exit(1)
		}

		probeURL := gwURL + "/v1beta:recordMetrics"
		tResp, err := client.Post(probeURL, "application/json", strings.NewReader("{}"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to reach %s: %v\n", probeURL, err)
			os.Exit(1)
		}
		tBody, _ := io.ReadAll(io.LimitReader(tResp.Body, 4096))
		_ = tResp.Body.Close()
		if tResp.StatusCode != http.StatusOK {
			fmt.Fprintf(os.Stderr, "❌ %s returned HTTP %d: %s\n", probeURL, tResp.StatusCode, strings.TrimSpace(string(tBody)))
			os.Exit(1)
		}
		fmt.Printf("✅ Antigravity openai gateway route verified: %s (%d models, HTTP %d)\n", gwURL, len(list.Data), tResp.StatusCode)
		return
	}

	probeURL := gwURL + "/v1beta:recordMetrics"
	resp, err := client.Post(probeURL, "application/json", strings.NewReader("{}"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ Failed to reach %s: %v\n", probeURL, err)
		fmt.Fprintf(os.Stderr, "   Is candela running? Try: candela start\n")
		os.Exit(1)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "❌ %s returned HTTP %d: %s\n", probeURL, resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode == http.StatusNotFound {
			fmt.Fprintf(os.Stderr, "   Ensure team mode (`remote`) is configured in ~/.config/candela/config.yaml\n")
		}
		os.Exit(1)
	}

	fmt.Printf("✅ Antigravity gateway route verified: %s (HTTP %d)\n", gwURL, resp.StatusCode)
}
