// candela is a lightweight reverse proxy and CLI for LLM observability.
// It runs on a developer's machine, providing traces, costs, and budgets
// for AI-powered dev tools.
//
// Usage:
//
//	candela start                      # start proxy in background
//	candela stop                       # stop the background proxy
//	candela restart                    # restart the background proxy
//	candela status                     # check if proxy is running
//	candela run                        # run in foreground (debug)
//	candela run --config ./my.yaml     # custom config
//	candela version                    # print version info
//
// Install:
//
//	brew install candelahq/tap/candela
package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/candelahq/candela/gen/go/candela/v1/candelav1connect"
	"github.com/candelahq/candela/pkg/cloudauth"
	"github.com/candelahq/candela/pkg/costcalc"
	"github.com/candelahq/candela/pkg/processor"
	"github.com/candelahq/candela/pkg/proxy"
	"github.com/candelahq/candela/pkg/proxy/worker"
	"github.com/candelahq/candela/pkg/runtime"
	"github.com/candelahq/candela/pkg/session"
	"github.com/candelahq/candela/pkg/storage"

	// Register runtime backends.
	_ "github.com/candelahq/candela/pkg/runtime/lmstudio"
	_ "github.com/candelahq/candela/pkg/runtime/ollama"
	_ "github.com/candelahq/candela/pkg/runtime/vllm"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/idtoken"
	"gopkg.in/yaml.v3"

	"github.com/candelahq/candela/pkg/storage/otlpexporter"
	sqlitestore "github.com/candelahq/candela/pkg/storage/sqlite"
)

//go:embed ui
var uiFS embed.FS

// Config holds the candela-local configuration.
type Config struct {
	Remote            string               `yaml:"remote"`              // Remote Candela server URL
	Audience          string               `yaml:"audience"`            // IAP OAuth Client ID (OIDC audience)
	IAPServiceAccount string               `yaml:"iap_service_account"` // SA to impersonate for IAP ID tokens
	AuthMode          string               `yaml:"auth_mode"`           // "auto" (default), "candela", "oidc", or "gcp"
	OIDC              cloudauth.OIDCConfig `yaml:"oidc"`                // Generic OIDC PKCE login config (Option 1)
	Port              int                  `yaml:"port"`                // Local port to listen on
	LMStudioPort      int                  `yaml:"lmstudio_port"`       // LM Studio compat listener port (default: 1234)
	LocalUpstream     string               `yaml:"local_upstream"`      // Local runtime URL (e.g. http://127.0.0.1:11434)
	StateDBPath       string               `yaml:"state_db_path"`       // Path to SQLite state DB (default: ~/.candela/state.db)

	// Runtime management configuration.
	RuntimeBackend string                `yaml:"runtime_backend"` // "ollama", "vllm", "lmstudio"
	RuntimeConfig  runtime.Config        `yaml:"runtime_config"`  // Host, port, args for the backend
	RuntimeManage  runtime.ManagerConfig `yaml:"runtime_manage"`  // Auto-start, auto-pull, models

	// Direct cloud providers (solo mode — call Gemini/Claude without a server).
	Providers           []LocalProvider          `yaml:"providers"`
	VertexAI            VertexAIConfig           `yaml:"vertex_ai"`
	AWS                 AWSConfig                `yaml:"aws"`
	MaxRequestCost      float64                  `yaml:"max_request_cost_usd"`   // Per-request cost cap (0 = disabled)
	DailyLimits         []proxy.SpendLimitConfig `yaml:"daily_limits"`           // Per-model daily spend limits
	DefaultMaxTokens    int                      `yaml:"default_max_tokens"`     // Injected when client omits max_tokens (default: 8192)
	MaxContentLen       int                      `yaml:"max_content_len"`        // Max span content length in characters (#590)
	MaxRequestBodyBytes int64                    `yaml:"max_request_body_bytes"` // Max incoming request body size in bytes (default: 32 MiB)
}

func (c Config) maxRequestBodyBytes() int64 {
	if c.MaxRequestBodyBytes > 0 {
		return c.MaxRequestBodyBytes
	}
	return proxy.DefaultMaxRequestBodyBytes
}

// LocalProvider configures a direct cloud provider for solo mode.
type LocalProvider struct {
	Name   string   `yaml:"name"`   // "google", "anthropic"
	Models []string `yaml:"models"` // Model IDs to expose (e.g. "gemini-2.5-pro")
}

// VertexAIConfig holds GCP Vertex AI settings for direct cloud providers.
type VertexAIConfig struct {
	Project   string `yaml:"project"` // GCP project ID (required)
	Region    string `yaml:"region"`  // GCP region (default: us-central1)
	Anthropic struct {
		CachingMode string `yaml:"caching_mode"` // off|auto|system-only (default: auto)
		CacheTTL    string `yaml:"cache_ttl"`    // 5m|1h (default: 5m)
	} `yaml:"anthropic"`

	// Deprecated fields — kept for detection only. Values are NOT wired
	// to any logic. When populated, configWarnings() returns migration hints.
	//
	// WARNING: These fields share YAML key names ("caching_mode", "cache_ttl")
	// with fields inside the Anthropic sub-struct. This works because Anthropic
	// is namespaced behind `yaml:"anthropic"`, so they resolve at different YAML
	// nesting levels. Do NOT use yaml:",inline" on Anthropic — it would create
	// ambiguous duplicate keys at the same level.
	DeprecatedCachingMode   string `yaml:"caching_mode"`   // moved to anthropic.caching_mode
	DeprecatedCacheTTL      string `yaml:"cache_ttl"`      // moved to anthropic.cache_ttl
	DeprecatedPromptCaching *bool  `yaml:"prompt_caching"` // removed — use anthropic.caching_mode
}

// configWarnings checks for deprecated config fields and returns
// human-readable migration warnings. Used for startup logging and
// the /_local/api/config response (surfaced in Desktop).
func configWarnings(cfg Config) []string {
	var warnings []string
	if cfg.VertexAI.DeprecatedCachingMode != "" {
		warnings = append(warnings, "vertex_ai.caching_mode has moved to vertex_ai.anthropic.caching_mode — update your config")
	}
	if cfg.VertexAI.DeprecatedCacheTTL != "" {
		warnings = append(warnings, "vertex_ai.cache_ttl has moved to vertex_ai.anthropic.cache_ttl — update your config")
	}
	if cfg.VertexAI.DeprecatedPromptCaching != nil {
		warnings = append(warnings, "vertex_ai.prompt_caching has been removed — use vertex_ai.anthropic.caching_mode instead")
	}
	return warnings
}

// thoughtCaptureWriter captures response body (bounded by maxBytes when > 0)
// while forwarding to client for thought_signature extraction.
type thoughtCaptureWriter struct {
	http.ResponseWriter
	buf        *bytes.Buffer
	statusCode int
	maxBytes   int
}

func (c *thoughtCaptureWriter) WriteHeader(code int) {
	c.statusCode = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *thoughtCaptureWriter) Write(b []byte) (int, error) {
	if c.buf != nil {
		if c.maxBytes <= 0 {
			c.buf.Write(b)
		} else if rem := c.maxBytes - c.buf.Len(); rem > 0 {
			if len(b) > rem {
				c.buf.Write(b[:rem])
			} else {
				c.buf.Write(b)
			}
		}
	}
	return c.ResponseWriter.Write(b)
}

func (c *thoughtCaptureWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *thoughtCaptureWriter) Header() http.Header {
	return c.ResponseWriter.Header()
}

// injectCacheHeaders sets Team Mode caching headers on the outbound request.
// Only injects if the request doesn't already carry the header (allowing
// per-request SDK overrides to take precedence). Called from the remoteProxy
// Director closure.
func injectCacheHeaders(req *http.Request, cfg VertexAIConfig) {
	if cfg.Anthropic.CacheTTL != "" && req.Header.Get(proxy.CacheTTLHeader) == "" {
		req.Header.Set(proxy.CacheTTLHeader, cfg.Anthropic.CacheTTL)
	}
	if cfg.Anthropic.CachingMode != "" && req.Header.Get(proxy.CachingHeader) == "" {
		req.Header.Set(proxy.CachingHeader, cfg.Anthropic.CachingMode)
	}
}

// AWSConfig holds AWS settings for Bedrock cloud providers.
type AWSConfig struct {
	Region  string `yaml:"region"`  // AWS region (default: us-east-1)
	Profile string `yaml:"profile"` // AWS CLI profile (default: "default")
}

// version is set at build time via ldflags.
var version = "dev"

// pidFilePath returns the path to the PID file: ~/.candela/candela.pid
func pidFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".candela", "candela.pid")
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	// Subcommand dispatch.
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}

	switch cmd {
	case "run":
		// Strip "run" from os.Args so flag.Parse sees the flags.
		os.Args = append(os.Args[:1], os.Args[2:]...)
		runForeground()
	case "start":
		cmdStart()
	case "stop":
		cmdStop()
	case "restart":
		cmdRestart()
	case "status":
		cmdStatus()
	case "doctor":
		cmdDoctorExpanded()
	case "watch":
		var watchArgs []string
		if len(os.Args) > 2 {
			watchArgs = os.Args[2:]
		}
		cmdWatch(watchArgs)
	case "auth":
		// Guard: os.Args[2:] is safe (returns [] when len==2), but be explicit.
		var authArgs []string
		if len(os.Args) > 2 {
			authArgs = os.Args[2:]
		}
		handleAuth(authArgs)
	case "forecast":
		cmdForecast()
	case "antigravity":
		var agyArgs []string
		if len(os.Args) > 2 {
			agyArgs = os.Args[2:]
		}
		handleAntigravity(agyArgs)
	case "version":
		fmt.Printf("candela %s\n", version)
	default:
		// No subcommand or unknown → show help.
		fmt.Fprintf(os.Stderr, `candela — LLM observability proxy

Usage:
  candela start          Start proxy in background
  candela stop           Stop the background proxy
  candela restart        Restart the background proxy
  candela status         Show proxy status
  candela doctor         Run diagnostic checks
  candela doctor --json  Output diagnostics as JSON
  candela doctor --fix   Fix port conflicts
  candela watch [flags]  Stream live traces
  candela run [flags]    Run in foreground
  candela antigravity    Google Antigravity Enterprise Gateway helpers
  candela auth login --provider gcp   Login to GCP via browser
  candela auth login --provider aws   Login to AWS
  candela auth status                 Show credential status
  candela auth token --provider gcp   Print a fresh access token
  candela forecast                    Show budget forecast
  candela forecast --json             Output forecast as JSON
  candela version                     Print version

Run flags:
  --config <path>        Config file (default: ~/.config/candela/config.yaml)
  --remote <url>         Remote Candela server URL
  --audience <id>        IAP OAuth Client ID
  --port <port>          Local port (default: 8181)
`)
		os.Exit(1)
	}
}

// parseConfigFlag extracts the --config path from CLI arguments, if specified.
func parseConfigFlag(args []string) string {
	for i, arg := range args {
		if arg == "--config" && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(arg, "--config=") {
			return strings.TrimPrefix(arg, "--config=")
		}
	}
	return ""
}

// cmdStart launches `candela run` as a background process and writes a PID file.
func cmdStart() {
	// Validate config file before launching daemon to fail fast on syntax errors.
	configPath := parseConfigFlag(os.Args[2:])
	if _, err := loadConfig(configPath); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	pidPath := pidFilePath()
	if pidPath == "" {
		slog.Error("cannot determine home directory")
		os.Exit(1)
	}

	// Check if already running.
	if data, err := os.ReadFile(pidPath); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			if processRunning(pid) {
				fmt.Printf("🕯️ candela is already running (PID %d)\n", pid)
				return
			}
		}
		// Stale PID file — clean up.
		_ = os.Remove(pidPath)
	}

	// Check if another process is already listening on the target port.
	// This catches cases where candela is managed externally (e.g. launchd/brew services)
	// and the PID file doesn't reflect the running process.
	port := resolvePort(os.Args[2:])
	if procs := findProcessesOnPort(port); len(procs) > 0 {
		p := procs[0]
		fmt.Printf("⚠️  port %d is already in use by %s (PID %d)\n", port, p.command, p.pid)
		if p.command == "candela" {
			// Check if candela might be managed by brew services.
			home, err := os.UserHomeDir()
			var plistExists bool
			if err == nil && home != "" {
				plistPath := filepath.Join(home, "Library", "LaunchAgents", "homebrew.mxcl.candela.plist")
				_, err = os.Stat(plistPath)
				plistExists = err == nil
			}
			if plistExists {
				fmt.Println("   It looks like candela is managed by brew services.")
				fmt.Println("   Use 'brew services restart candela' or 'brew services stop candela' first.")
			} else {
				fmt.Println("   candela is already running.")
				fmt.Println("   Use 'candela stop' first, then try again.")
			}
		} else {
			fmt.Printf("   Run 'candela doctor --fix' to kill the conflicting process.\n")
		}
		os.Exit(1)
	}

	// Ensure ~/.candela/ exists.
	if err := os.MkdirAll(filepath.Dir(pidPath), 0o700); err != nil {
		slog.Error("failed to create candela directory", "error", err)
		os.Exit(1)
	}

	// Find our own executable.
	exe, err := os.Executable()
	if err != nil {
		slog.Error("cannot find candela executable", "error", err)
		os.Exit(1)
	}

	// Open log file for the background process.
	// Rotate: truncate if over 10 MB to prevent unbounded growth.
	logPath := filepath.Join(filepath.Dir(pidPath), "candela.log")
	const maxLogSize = 10 << 20 // 10 MB
	if info, err := os.Stat(logPath); err == nil && info.Size() > maxLogSize {
		_ = os.Truncate(logPath, 0)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		slog.Warn("cannot open log file — background output will be lost", "path", logPath, "error", err)
	}

	// Forward any extra args after "start" to "run".
	args := append([]string{"run"}, os.Args[2:]...)
	cmd := exec.Command(exe, args...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	configureBackgroundCommand(cmd)

	if err := cmd.Start(); err != nil {
		slog.Error("failed to start candela", "error", err)
		os.Exit(1)
	}

	// Write PID file.
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		slog.Warn("failed to write PID file", "path", pidPath, "error", err)
	}

	// port was already resolved above for the conflict check.

	fmt.Printf("🕯️ candela started (PID %d)\n", cmd.Process.Pid)
	fmt.Printf("   proxy: http://127.0.0.1:%d\n", port)
	fmt.Printf("   UI:    http://127.0.0.1:%d/_local/\n", port)
	fmt.Printf("   logs:  %s\n", logPath)
}

// cmdStop reads the PID file and sends SIGTERM.
func cmdStop() {
	pidPath := pidFilePath()
	if pidPath == "" {
		slog.Error("cannot determine home directory")
		os.Exit(1)
	}

	data, err := os.ReadFile(pidPath)
	if err != nil {
		fmt.Println("candela is not running (no PID file)")
		return
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		fmt.Println("candela is not running (invalid PID file)")
		_ = os.Remove(pidPath)
		return
	}

	process, err := os.FindProcess(pid)
	if err != nil || !processRunning(pid) {
		fmt.Println("candela is not running (stale PID file)")
		_ = os.Remove(pidPath)
		return
	}

	if err := terminateProcess(process); err != nil {
		slog.Error("failed to stop candela", "pid", pid, "error", err)
		os.Exit(1)
	}

	// Wait for graceful exit (up to 5 seconds).
	exited := false
	for i := 0; i < 50; i++ {
		if !processRunning(pid) {
			exited = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !exited {
		fmt.Println("⚠  Graceful shutdown timed out, force killing...")
		_ = forceKillProcess(process)
		for i := 0; i < 30; i++ {
			time.Sleep(100 * time.Millisecond)
			if !processRunning(pid) {
				break
			}
		}
	}

	_ = os.Remove(pidPath)
	fmt.Printf("🛑 candela stopped (PID %d)\n", pid)
}

// stopProcess reads the PID file at pidPath, sends SIGTERM to the process,
// waits for it to exit, and cleans up the PID file. If the process does not
// exit within 5 seconds, it sends SIGKILL. Returns nil if the process was
// stopped (or was not running). Returns an error only if a running process
// could not be stopped.
func stopProcess(pidPath string) error {
	data, err := os.ReadFile(pidPath)
	if err != nil {
		// No PID file — nothing to stop.
		return nil
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		// Invalid PID file — clean up and move on.
		_ = os.Remove(pidPath)
		return nil
	}

	proc, err := os.FindProcess(pid)
	if err != nil || !processRunning(pid) {
		// Process not running — clean up stale PID file.
		_ = os.Remove(pidPath)
		return nil
	}

	fmt.Printf("⏹  Stopping process %d...\n", pid)
	if err := terminateProcess(proc); err != nil {
		return fmt.Errorf("failed to stop PID %d: %w", pid, err)
	}

	// Wait for process to fully exit (up to 5 seconds).
	exited := false
	for i := 0; i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
		if !processRunning(pid) {
			exited = true
			break
		}
	}
	if !exited {
		// Force kill if graceful shutdown timed out.
		fmt.Println("⚠  Graceful shutdown timed out, force killing...")
		_ = forceKillProcess(proc)
		// Wait for SIGKILL to take effect (up to 3 seconds).
		for i := 0; i < 30; i++ {
			time.Sleep(100 * time.Millisecond)
			if !processRunning(pid) {
				break
			}
		}
	}

	// Clean up PID file.
	_ = os.Remove(pidPath)
	fmt.Printf("🛑 Stopped (PID %d)\n", pid)
	return nil
}

// cmdRestart gracefully stops the running proxy (if any) and starts it again.
// If the proxy is not running, it simply starts it.
func cmdRestart() {
	pidPath := pidFilePath()
	if pidPath == "" {
		slog.Error("cannot determine home directory")
		os.Exit(1)
	}

	fmt.Println("🔄 Restarting Candela...")

	if err := stopProcess(pidPath); err != nil {
		slog.Error("failed to stop candela", "error", err)
		os.Exit(1)
	}

	fmt.Println("▶  Starting Candela...")
	cmdStart()
}

// cmdStatus checks the PID file and health endpoint.
func cmdStatus() {
	pidPath := pidFilePath()
	if pidPath == "" {
		fmt.Println("● candela: stopped")
		return
	}

	data, err := os.ReadFile(pidPath)
	if err != nil {
		fmt.Println("● candela: stopped")
		return
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		fmt.Println("● candela: stopped (invalid PID file)")
		return
	}

	if !processRunning(pid) {
		fmt.Println("● candela: stopped (stale PID file)")
		_ = os.Remove(pidPath)
		return
	}

	// Check health endpoint — /_local/ is always served regardless of mode.
	port := resolvePort(nil)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/_local/", port))
	status := "running (not responding)"
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == 200 {
			status = "running"
		}
	}

	fmt.Printf("● candela: %s\n", status)
	fmt.Printf("  PID:   %d\n", pid)
	fmt.Printf("  proxy: http://127.0.0.1:%d\n", port)
	fmt.Printf("  UI:    http://127.0.0.1:%d/_local/\n", port)
}

// cmdDoctorPortConflicts checks for port conflicts and optionally kills conflicting processes.
func cmdDoctorPortConflicts(fix bool) {
	cfg, err := loadConfig("")
	if err != nil {
		fmt.Printf("⚠️  Skipping port conflict checks: %v\n", err)
		return
	}

	port := resolvePort(os.Args[2:])
	lmPort := 1234 // default LM Studio compat port
	if cfg.LMStudioPort != 0 {
		lmPort = cfg.LMStudioPort
	}

	// Read our own PID file so we can exclude our own process from conflicts.
	ownPID := 0
	if pidPath := pidFilePath(); pidPath != "" {
		if data, err := os.ReadFile(pidPath); err == nil {
			ownPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
	}

	// Collect conflicts grouped by PID.
	type conflictInfo struct {
		PID     int
		Command string
		Ports   []int
	}
	conflictsByPID := make(map[int]*conflictInfo)
	var conflictOrder []int // preserve discovery order

	ports := []struct {
		port int
		name string
	}{
		{port, "proxy"},
		{lmPort, "LM Studio compat"},
	}

	for _, p := range ports {
		procs := findProcessesOnPort(p.port)
		hasConflict := false
		for _, proc := range procs {
			if proc.pid == ownPID {
				continue
			}
			hasConflict = true
			if c, ok := conflictsByPID[proc.pid]; ok {
				c.Ports = append(c.Ports, p.port)
			} else {
				conflictsByPID[proc.pid] = &conflictInfo{
					PID:     proc.pid,
					Command: proc.command,
					Ports:   []int{p.port},
				}
				conflictOrder = append(conflictOrder, proc.pid)
			}
		}
		if !hasConflict {
			fmt.Printf("✅ port %d (%s): clear\n", p.port, p.name)
		}
	}

	if len(conflictsByPID) == 0 {
		fmt.Println("\n🩺 No port conflicts detected.")
		return
	}

	// Print conflicts grouped by process.
	launchdManaged := false
	for _, pid := range conflictOrder {
		c := conflictsByPID[pid]
		portStrs := make([]string, len(c.Ports))
		for i, p := range c.Ports {
			portStrs[i] = strconv.Itoa(p)
		}
		fmt.Printf("⚠️  PID %d (%s) is using port %s\n", c.PID, c.Command, strings.Join(portStrs, ", "))
		if isLaunchdManaged(c.PID) {
			launchdManaged = true
			fmt.Printf("   ↳ managed by launchd (brew services)\n")
		}
	}

	if launchdManaged {
		fmt.Println("\n⚠️  Process is managed by launchd — killing it will cause respawn.")
		fmt.Println("   Use: brew services stop candela")
		if !fix {
			return
		}
	}

	if !fix {
		fmt.Println("\nRun 'candela doctor --fix' to kill conflicting processes.")
		return
	}

	// Kill conflicting processes (deduplicated by PID).
	for _, pid := range conflictOrder {
		c := conflictsByPID[pid]
		proc, err := os.FindProcess(c.PID)
		if err != nil {
			fmt.Printf("❌ could not find PID %d: %v\n", c.PID, err)
			continue
		}
		if err := terminateProcess(proc); err != nil {
			if err := forceKillProcess(proc); err != nil {
				fmt.Printf("❌ could not kill PID %d: %v\n", c.PID, err)
				continue
			}
		} else {
			// Give the process a moment to exit gracefully.
			for i := 0; i < 20; i++ {
				if !processRunning(c.PID) {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if processRunning(c.PID) {
				_ = forceKillProcess(proc)
			}
		}
		fmt.Printf("🔪 killed PID %d (%s)\n", c.PID, c.Command)
	}

	// Clean up stale PID file only if the tracked process is no longer running.
	if pidPath := pidFilePath(); pidPath != "" && ownPID > 0 {
		if !processRunning(ownPID) {
			_ = os.Remove(pidPath)
		}
	}

	fmt.Println("\n✅ Ports cleared. Run 'candela start' to start fresh.")
}

// portProcessInfo holds info about a process listening on a port.
type portProcessInfo struct {
	pid     int
	command string
}

// resolvePort returns the configured port by checking args then config file.
func resolvePort(args []string) int {
	// Check --port in args.
	for i, arg := range args {
		if arg == "--port" && i+1 < len(args) {
			if p, err := strconv.Atoi(args[i+1]); err == nil {
				return p
			}
		}
		if strings.HasPrefix(arg, "--port=") {
			if p, err := strconv.Atoi(strings.TrimPrefix(arg, "--port=")); err == nil {
				return p
			}
		}
	}
	// Check config file.
	configPath := parseConfigFlag(args)
	if cfg, err := loadConfig(configPath); err == nil && cfg.Port != 0 {
		return cfg.Port
	}
	return 8181
}

// runForeground runs the proxy in the foreground (the original main behavior).
func runForeground() {
	// ── Flags ──
	var (
		configPath string
		remote     string
		audience   string
		port       int
	)
	flag.StringVar(&configPath, "config", "", "path to config file (default: ~/.config/candela/config.yaml)")
	flag.StringVar(&remote, "remote", "", "remote Candela server URL")
	flag.StringVar(&audience, "audience", "", "IAP OAuth Client ID")
	flag.IntVar(&port, "port", 0, "local port (default: 8181)")
	flag.Parse()

	// ── Load config ──
	cfg, err := loadConfig(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	// CLI flags override config file.
	if remote != "" {
		cfg.Remote = remote
	}
	if audience != "" {
		cfg.Audience = audience
	}
	if port != 0 {
		cfg.Port = port
	}
	if cfg.Port == 0 {
		cfg.Port = 8181
	}

	// Check for deprecated config fields and warn the user.
	if warnings := configWarnings(*cfg); len(warnings) > 0 {
		for _, w := range warnings {
			slog.Warn("⚠️  DEPRECATED CONFIG: " + w)
		}
	}

	// ── Validate & mode detection ──
	ctx := context.Background()
	soloMode := cfg.Remote == ""

	var remoteProxy *httputil.ReverseProxy
	var spanProc *processor.SpanProcessor
	var traceReader storage.SpanReader

	if soloMode {
		slog.Info("🏠 solo mode — no remote server configured, local-only operation")
		if cfg.Audience != "" {
			slog.Warn("audience is set but remote is empty — audience will be ignored")
		}

		// Initialize local traces store for observability.
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			slog.Warn("could not resolve home directory — observability disabled", "error", homeErr)
		} else {
			tracesDir := filepath.Join(home, ".candela")
			if err := os.MkdirAll(tracesDir, 0o700); err != nil {
				slog.Warn("failed to create traces directory", "path", tracesDir, "error", err)
			}
			tracesPath := filepath.Join(tracesDir, "traces.db")
			traceStore, err := sqlitestore.New(sqlitestore.Config{Path: tracesPath})
			if err != nil {
				slog.Warn("failed to initialize traces store — observability disabled", "error", err)
			} else {
				defer func() { _ = traceStore.Close() }()
				calc := costcalc.New()
				spanProc = processor.New([]storage.SpanWriter{traceStore}, calc, 50)
				go spanProc.Run(ctx)
				defer spanProc.Stop()
				traceReader = traceStore
				slog.Info("📊 local traces enabled", "path", tracesPath)
			}
		}
	} else {
		remoteURL, err := url.Parse(cfg.Remote)
		if err != nil {
			slog.Error("invalid remote URL", "url", cfg.Remote, "error", err)
			os.Exit(1)
		}

		// ── Get auth token source (Candela CLI token, OIDC PKCE, or Google/IAP ADC) ──
		auth, err := resolveAuthStrategy(ctx, cfg, idtoken.NewTokenSource, google.DefaultTokenSource)
		if err != nil {
			slog.Error("failed to resolve auth strategy", "error", err)
			os.Exit(1)
		}
		tokenSource := auth.tokenSource
		userTokenSource := auth.userTokenSource
		useIAPProxyAuth := auth.strategy == strategyDirectIDToken || auth.strategy == strategyIAPImpersonation

		// ── Build reverse proxy ──
		remoteProxy = &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				// Rewrite the request to point at the remote server.
				r.Out.URL.Scheme = remoteURL.Scheme
				r.Out.URL.Host = remoteURL.Host
				r.Out.Host = remoteURL.Host

				// Inject auth tokens for IAP (when applicable) + backend server.
				token, err := tokenSource.Token()
				if err != nil {
					slog.Error("failed to get auth token", "error", err)
					return
				}

				if useIAPProxyAuth {
					// Proxy-Authorization: consumed by IAP at the load balancer.
					r.Out.Header.Set("Proxy-Authorization", "Bearer "+token.AccessToken)
				} else {
					r.Out.Header.Del("Proxy-Authorization")
				}

				if userTokenSource != nil {
					// Dual-token mode (IAP impersonation):
					// - Authorization gets the IAP ID token (IAP validates this
					//   and replaces it with its own JWT before forwarding)
					// - X-Candela-Auth gets the user's ADC OAuth2 access token
					//   (the server checks this first for user identity)
					r.Out.Header.Set("Authorization", "Bearer "+token.AccessToken)
					userToken, err := userTokenSource.Token()
					if err != nil {
						slog.Error("failed to get user auth token", "error", err)
						return
					}
					r.Out.Header.Set("X-Candela-Auth", "Bearer "+userToken.AccessToken)
				} else {
					// Single-token mode: same token for server (and IAP if enabled).
					r.Out.Header.Set("Authorization", "Bearer "+token.AccessToken)
					r.Out.Header.Set("X-Candela-Auth", "Bearer "+token.AccessToken)
				}

				// Preserve the original path.
				if _, ok := r.Out.Header["User-Agent"]; !ok {
					r.Out.Header.Set("User-Agent", "candela/1.0")
				}

				// Strip hop-by-hop headers that break HTTP/2 upstream.
				// Clients (JetBrains/ktor) may send Upgrade: h2c which causes
				// "http2: invalid Upgrade request header" on the remote connection.
				r.Out.Header.Del("Upgrade")
				r.Out.Header.Del("Connection")
				r.Out.Header.Del("HTTP2-Settings")

				// Inject developer's Anthropic cache preferences for Team Mode.
				// These headers are read by the server's proxy and stripped
				// before forwarding to upstream LLM providers.
				injectCacheHeaders(r.Out, cfg.VertexAI)
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				slog.Error("proxy error", "path", r.URL.Path, "error", err)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "remote server unavailable"})
			},
			// Normalize SSE response headers for ktor compatibility.
			// Runs before the response is written to the client.
			ModifyResponse: func(resp *http.Response) error {
				ct := resp.Header.Get("Content-Type")
				if strings.HasPrefix(ct, "text/event-stream") {
					if ct != "text/event-stream" {
						resp.Header.Set("Content-Type", "text/event-stream")
					}
					resp.Header.Del("Content-Length")
					// Strip upstream provider headers that LM Studio wouldn't send.
					for _, h := range []string{"Server", "Alt-Svc", "Via",
						"X-Frame-Options", "X-Xss-Protection", "X-Accel-Buffering",
						"X-Vertex-Ai-Received-Request-Id", "Request-Id"} {
						resp.Header.Del(h)
					}
				}
				return nil
			},
			// Flush immediately so SSE chunks stream to the client without
			// buffering. Without this, responses are fully buffered and slow
			// models (Claude, Qwen) cause client-side timeouts.
			FlushInterval: -1, // -1 = flush every chunk immediately
		}

		// Initialize local traces store for offline sync.
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			slog.Warn("could not resolve home directory — offline sync disabled", "error", homeErr)
		} else {
			tracesDir := filepath.Join(home, ".candela")
			if err := os.MkdirAll(tracesDir, 0o700); err != nil {
				slog.Warn("failed to create traces directory", "path", tracesDir, "error", err)
			}
			tracesPath := filepath.Join(tracesDir, "traces.db")
			traceStore, err := sqlitestore.New(sqlitestore.Config{Path: tracesPath})
			if err != nil {
				slog.Warn("failed to initialize traces store — offline sync disabled", "error", err)
			} else {
				defer func() { _ = traceStore.Close() }()

				// OTLP exporter pointing to Candela server
				// For HTTP, standard path is /v1/traces
				endpoint := singleJoiningSlash(cfg.Remote, "/v1/traces")

				// Re-use tokenSource for the exporter's Auth header if needed
				var headers map[string]string
				if token, err := tokenSource.Token(); err == nil {
					headers = map[string]string{
						"Authorization": "Bearer " + token.AccessToken,
					}
				}

				otlpCfg := otlpexporter.Config{
					Endpoint:    endpoint,
					Protocol:    "http",
					Headers:     headers,
					Compression: "gzip",
				}

				upstream, err := otlpexporter.New(ctx, otlpCfg)
				if err != nil {
					slog.Warn("failed to initialize OTLP exporter for sync worker", "error", err)
				} else {
					defer func() { _ = upstream.Close() }()

					// Start the Sync Worker
					syncWorker := worker.NewSyncWorker(traceStore, upstream, 5*time.Second)
					syncWorker.Start()
					defer syncWorker.Stop()

					// Also initialize spanProc to capture local runtime traces
					calc := costcalc.New()
					spanProc = processor.New([]storage.SpanWriter{traceStore}, calc, 50)
					go spanProc.Run(ctx)
					defer spanProc.Stop()
					traceReader = traceStore

					slog.Info("🔄 offline sync worker enabled", "endpoint", endpoint)
				}
			}
		}
	}

	// ── Local runtime proxy ──
	// If a local upstream is configured, route /proxy/local/ directly to the
	// local runtime (Ollama, vLLM, LM Studio) without a cloud round-trip.
	mux := http.NewServeMux()

	if cfg.LocalUpstream != "" {
		localURL, err := url.Parse(cfg.LocalUpstream)
		if err != nil {
			slog.Error("invalid local_upstream URL", "url", cfg.LocalUpstream, "error", err)
			os.Exit(1)
		}

		localProxy := &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				// Strip the /proxy/local prefix and prepend the upstream path.
				r.Out.URL.Scheme = localURL.Scheme
				r.Out.URL.Host = localURL.Host
				r.Out.Host = localURL.Host
				stripped := strings.TrimPrefix(r.Out.URL.Path, "/proxy/local")
				if stripped == "" {
					stripped = "/"
				}
				r.Out.URL.Path = singleJoiningSlash(localURL.Path, stripped)
				if _, ok := r.Out.Header["User-Agent"]; !ok {
					r.Out.Header.Set("User-Agent", "candela/1.0")
				}
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				slog.Error("local proxy error", "path", r.URL.Path, "error", err)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "local runtime unavailable"})
			},
		}
		mux.Handle("/proxy/local/", localProxy)
		slog.Info("🏠 local runtime proxy enabled", "upstream", cfg.LocalUpstream)
	}

	// ── Runtime management (ConnectRPC + embedded UI) ──
	var mgr *runtime.Manager
	var stateDB *StateDB

	// Open state DB (best-effort — not required to run).
	statePath := cfg.StateDBPath
	if statePath == "" {
		statePath = "~/.candela/state.db"
	}
	stateDB, err = openStateDB(statePath)
	if err != nil {
		slog.Warn("state DB unavailable (running without persistence)", "error", err)
		stateDB = nil
	} else {
		slog.Info("📦 state DB opened", "path", statePath)
	}

	if cfg.RuntimeBackend != "" {
		rt, err := runtime.New(cfg.RuntimeBackend, cfg.RuntimeConfig)
		if err != nil {
			slog.Error("failed to create runtime", "backend", cfg.RuntimeBackend, "error", err)
			os.Exit(1)
		}
		mgr = runtime.NewManager(rt, cfg.RuntimeManage)
		if err := mgr.Start(ctx); err != nil {
			slog.Error("failed to start runtime manager", "error", err)
			os.Exit(1)
		}
		// Record in state DB.
		if stateDB != nil {
			_ = stateDB.SetRuntimeState(cfg.RuntimeBackend, "")
		}
	}

	// Mount ConnectRPC RuntimeService.
	handler := newRuntimeHandler(mgr, stateDB, ctx)
	rpcPath, rpcHandler := candelav1connect.NewRuntimeServiceHandler(handler)
	mux.Handle(rpcPath, rpcHandler)

	// Mount active pulls REST endpoint for the embedded UI.
	mux.HandleFunc("/_local/api/pulls", handler.ServeActivePulls)

	// Mount embedded UI at /_local/.
	uiContent, err := fs.Sub(uiFS, "ui")
	if err != nil {
		slog.Error("failed to load embedded UI", "error", err)
		os.Exit(1)
	}
	mux.Handle("/_local/", http.StripPrefix("/_local/", http.FileServer(http.FS(uiContent))))

	slog.Info("🔧 management UI enabled",
		"ui", fmt.Sprintf("http://127.0.0.1:%d/_local/", cfg.Port),
		"rpc", rpcPath)

	// Register traces API endpoint (solo mode observability).
	mux.Handle("/_local/api/traces", newTracesHandler(traceReader))
	mux.Handle("/_local/api/leaderboard", newLeaderboardHandler(traceReader))
	mux.Handle("/api/v1/leaderboard/tenants", newLeaderboardHandler(traceReader))
	mux.Handle("/_local/api/watch", newWatchHandler(spanProc))

	// Register runtime config API — cloudProxy is nil until built below.
	configAPI := &localAPI{}
	mux.HandleFunc("GET /_local/api/config", configAPI.handleGetConfig)
	mux.HandleFunc("POST /_local/api/config/caching", configAPI.handleSetCaching)

	// Gemini thought_signature local intercept for remote mode (makes opencode testable locally without server deploy)
	// The remote server also has this logic, but local intercept allows immediate validation when using OpenAI-compat gemini-oai with thinking+tools.
	thoughtStore := proxy.NewThoughtSignatureStore(15 * time.Minute)
	geminiThoughtMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Only intercept gemini-oai (and google) with tools
			if !strings.HasPrefix(r.URL.Path, "/proxy/gemini-oai/") && !strings.HasPrefix(r.URL.Path, "/proxy/google/") && !strings.HasPrefix(r.URL.Path, "/proxy/gemini-vertex/") {
				next.ServeHTTP(w, r)
				return
			}
			// Read request body (capped at cfg.maxRequestBodyBytes())
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, cfg.maxRequestBodyBytes()))
			if err != nil {
				slog.Warn("thought_middleware: failed to read request", "error", err)
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					http.Error(w, `{"error":"request body too large"}`, http.StatusRequestEntityTooLarge)
				} else {
					http.Error(w, `{"error":"failed to read request body"}`, http.StatusBadRequest)
				}
				return
			}
			_ = r.Body.Close()
			provider := "gemini-oai"
			if strings.HasPrefix(r.URL.Path, "/proxy/google/") {
				provider = "google"
			} else if strings.HasPrefix(r.URL.Path, "/proxy/gemini-vertex/") {
				provider = "gemini-vertex"
			}
			injected := thoughtStore.InjectIntoRequest(body, provider)
			if !bytes.Equal(injected, body) {
				slog.Info("thought_signature: injected in main middleware", "provider", provider)
				body = injected
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}
			r.ContentLength = int64(len(body))
			// Capture response while forwarding (bounded at 10 MiB to keep memory safe on 60m streams)
			capWriter := &thoughtCaptureWriter{ResponseWriter: w, buf: &bytes.Buffer{}, maxBytes: 10 << 20}
			next.ServeHTTP(capWriter, r)
			// Extract and store signatures from response
			if capWriter.statusCode == 0 || capWriter.statusCode == 200 {
				ct := capWriter.Header().Get("Content-Type")
				data := capWriter.buf.Bytes()
				if len(data) > 0 {
					if strings.Contains(ct, "text/event-stream") {
						thoughtStore.ExtractAndStoreFromStream(data, provider)
					} else {
						thoughtStore.ExtractAndStoreFromResponse(data, provider)
					}
				}
			}
		})
	}
	// Stub Antigravity root-level telemetry calls locally so openai-mode
	// clients don't hit UI/LB 404s or cold-start delays.
	registerAntigravityTelemetryStubs(mux)

	// Capture writer for thought_signature middleware
	// Everything else → remote Candela server (if configured).
	if remoteProxy != nil {
		mux.Handle("/proxy/gemini-oai/", geminiThoughtMiddleware(remoteProxy))
		mux.Handle("/proxy/google/", geminiThoughtMiddleware(remoteProxy))
		mux.Handle("/proxy/gemini-vertex/", geminiThoughtMiddleware(remoteProxy))
		mux.Handle("/", remoteProxy)
	} else {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "solo mode — no remote server configured"})
		})
	}

	addr := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      60 * time.Minute, // generous for streaming LLM responses (Enterprise Gateway 60m)
		IdleTimeout:       120 * time.Second,
	}

	// ── LM Studio compat listener ──
	// Starts a secondary listener on a separate port (default 1234) so IntelliJ's
	// "Enable LM Studio" checkbox works with zero URL changes.
	// Uses a smart handler that merges local runtime models with remote cloud
	// models and routes chat/completions to the right backend.
	lmPort := cfg.LMStudioPort
	if lmPort == 0 {
		lmPort = 1234
	}
	var lmSrv *http.Server

	// Build a local proxy for the runtime (use explicit local_upstream or runtime endpoint).
	var runtimeLocalProxy *httputil.ReverseProxy
	if cfg.LocalUpstream != "" {
		// Reuse the already-configured local upstream proxy target.
		runtimeLocalProxy = buildLocalProxy(cfg.LocalUpstream)
	} else if mgr != nil {
		// Auto-create a local proxy pointing at the runtime endpoint.
		runtimeLocalProxy = buildLocalProxy(mgr.Runtime().Endpoint())
	}

	// Create the session resolver chain for conversation tracking.
	sessionResolver := session.NewChainResolver(
		session.NewHeaderResolver(""),              // Explicit X-Session-Id header wins.
		session.NewUserMsgResolver(30*time.Minute), // Heuristic: first user message fingerprint.
	)

	// Build the smart LM handler.
	// In solo mode with traces enabled, wrap local proxy with span capture.
	var localHandler http.Handler
	if runtimeLocalProxy != nil {
		localHandler = newSpanCaptureWithLimit(runtimeLocalProxy, spanProc, sessionResolver, cfg.maxRequestBodyBytes())
	}

	// Build direct cloud proxy if providers are configured (solo + cloud mode).
	var cloudProxy *proxy.Proxy
	var cloudCalc *costcalc.Calculator
	cloudModels := make(map[string]string)
	if soloMode && len(cfg.Providers) > 0 {
		cloudProxy, cloudModels, cloudCalc = buildCloudProxy(*cfg, spanProc)
	}
	// Wire the cloud proxy and shared calculator into the config API for runtime caching control (#521).
	configAPI.cloudProxy = cloudProxy
	configAPI.calc = cloudCalc
	configAPI.configWarnings = configWarnings(*cfg)

	lmH := newLMHandler(mgr, remoteProxy, runtimeLocalProxy, localHandler, cloudProxy, cloudModels, cloudCalc, soloMode, cfg.DefaultMaxTokens)
	lmH.maxRequestBodyBytes = cfg.maxRequestBodyBytes()
	lmAddr := fmt.Sprintf("127.0.0.1:%d", lmPort)

	// ── Graceful shutdown ──
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if soloMode {
			slog.Info("🕯️ candela started (solo mode)",
				"local", fmt.Sprintf("http://%s", addr))
		} else {
			slog.Info("🕯️ candela proxy started",
				"local", fmt.Sprintf("http://%s", addr),
				"remote", cfg.Remote,
				"audience", cfg.Audience[:min(20, len(cfg.Audience))]+"...")
			logFields := []any{
				"openai", fmt.Sprintf("http://%s/proxy/openai/v1", addr),
				"anthropic", fmt.Sprintf("http://%s/proxy/anthropic/", addr),
				"google", fmt.Sprintf("http://%s/proxy/google/", addr),
			}
			if cfg.LocalUpstream != "" {
				logFields = append(logFields, "local", fmt.Sprintf("http://%s/proxy/local/v1", addr))
			}
			slog.Info("Point your tools at:", logFields...)
		}

		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	// Start LM Studio compat listener on separate port.
	lmSrv = &http.Server{
		Addr:              lmAddr,
		Handler:           lmH,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      60 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		slog.Info("🖥️ LM Studio compat listener started",
			"addr", fmt.Sprintf("http://%s", lmAddr),
			"models", fmt.Sprintf("http://%s/v1/models", lmAddr))
		if err := lmSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("LM Studio listener failed (port may be in use)", "addr", lmAddr, "error", err)
		}
	}()

	select {
	case err := <-errCh:
		slog.Error("server failed to start", "error", err)
	case <-sigCtx.Done():
	}
	slog.Info("shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if lmSrv != nil {
		if err := lmSrv.Shutdown(shutdownCtx); err != nil {
			slog.Error("LM Studio shutdown error", "error", err)
		}
	}
	if mgr != nil {
		if err := mgr.Stop(shutdownCtx); err != nil {
			slog.Error("runtime manager shutdown error", "error", err)
		}
	}
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown error", "error", err)
	}
	if stateDB != nil {
		_ = stateDB.Close()
	}
	slog.Info("candela stopped")
}

// loadConfig reads the candela-local config file.
// Search order:
//  1. --config flag
//  2. $CANDELA_CONFIG env var
//  3. ~/.config/candela/config.yaml  (preferred — works on all platforms)
//  4. os.UserConfigDir()/candela/config.yaml  (~/Library/Application Support on macOS)
//  5. ~/.candela.yaml  (legacy)
func loadConfig(configPath string) (*Config, error) {
	if configPath == "" {
		configPath = os.Getenv("CANDELA_CONFIG")
	}
	if configPath == "" {
		// Check ~/.config/candela/config.yaml explicitly — this is the
		// documented preferred location and works cross-platform regardless
		// of what os.UserConfigDir() returns (which is ~/Library/Application
		// Support on macOS, not ~/.config).
		if home, err := os.UserHomeDir(); err == nil {
			dotConfigPath := filepath.Join(home, ".config", "candela", "config.yaml")
			if _, err := os.Stat(dotConfigPath); err == nil {
				configPath = dotConfigPath
			}
		}
	}
	if configPath == "" {
		// Platform-native config dir (e.g. ~/Library/Application Support on macOS).
		if configDir, err := os.UserConfigDir(); err == nil {
			nativePath := filepath.Join(configDir, "candela", "config.yaml")
			if _, err := os.Stat(nativePath); err == nil {
				configPath = nativePath
			}
		}
		// Fallback to legacy location.
		if configPath == "" {
			if home, err := os.UserHomeDir(); err == nil {
				configPath = filepath.Join(home, ".candela.yaml")
			}
		}
	}

	cfg := &Config{}
	if configPath == "" {
		return cfg, nil
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		slog.Error("failed to read config file", "path", configPath, "error", err)
		return nil, fmt.Errorf("failed to read config file %s: %w", configPath, err)
	}

	// Strip common leading indent (handles terraform output which indents
	// the entire block uniformly). We detect the indent of the first non-empty,
	// non-comment line and strip that prefix from all lines. This preserves
	// nested YAML structure unlike TrimSpace.
	lines := strings.Split(string(data), "\n")
	indent := ""
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		break
	}
	if indent != "" {
		for i, line := range lines {
			lines[i] = strings.TrimPrefix(line, indent)
		}
	}
	cleaned := strings.Join(lines, "\n")

	if err := yaml.Unmarshal([]byte(cleaned), cfg); err != nil {
		slog.Error("failed to parse config file", "path", configPath, "error", err)
		return nil, fmt.Errorf("failed to parse config file %s: %w", configPath, err)
	}

	slog.Info("loaded config", "path", configPath)
	return cfg, nil
}

// singleJoiningSlash joins two URL path segments with exactly one slash.
// This is the same logic used by net/http/httputil.NewSingleHostReverseProxy.
func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	}
	return a + b
}

// buildLocalProxy creates a reverse proxy to a local runtime endpoint.
func buildLocalProxy(upstream string) *httputil.ReverseProxy {
	u, err := url.Parse(upstream)
	if err != nil {
		slog.Warn("invalid local proxy URL", "url", upstream, "error", err)
		return nil
	}
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = u.Scheme
			r.Out.URL.Host = u.Host
			r.Out.Host = u.Host
			if _, ok := r.Out.Header["User-Agent"]; !ok {
				r.Out.Header.Set("User-Agent", "candela/1.0")
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Error("local proxy error", "path", r.URL.Path, "error", err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "local runtime unavailable"})
		},
	}
}

// buildCloudProxy creates a proxy.Proxy for direct cloud model access in solo mode.
// Uses Google ADC for authentication to Vertex AI endpoints (Gemini + Anthropic).
func buildCloudProxy(cfg Config, submitter *processor.SpanProcessor) (*proxy.Proxy, map[string]string, *costcalc.Calculator) {
	region := cfg.VertexAI.Region
	if env := os.Getenv("CANDELA_VERTEX_REGION"); env != "" {
		region = env
	}
	if region == "" {
		region = "us-central1"
	}

	// Check if any provider needs GCP credentials.
	needsGCP := false
	needsAWS := false
	for _, lp := range cfg.Providers {
		switch lp.Name {
		case "google", "gemini", "anthropic", "anthropic-vertex", "gemini-vertex", "mistral", "deepseek", "qwen":
			needsGCP = true
		case "anthropic-bedrock":
			needsAWS = true
		}
	}

	// Resolve GCP project and ADC only if needed.
	var project string
	var tokenSource oauth2.TokenSource
	if needsGCP {
		project = cfg.VertexAI.Project
		if project == "" {
			// Try gcloud config as fallback.
			gcloudCtx, gcloudCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer gcloudCancel()
			if out, err := exec.CommandContext(gcloudCtx, "gcloud", "config", "get", "project").Output(); err == nil {
				project = strings.TrimSpace(string(out))
				if project != "" {
					slog.Warn("vertex_ai.project not set in config, using gcloud default", "project", project)
				}
			}
		}
		if project == "" {
			slog.Error("vertex_ai.project is required for GCP providers — set it in ~/.config/candela/config.yaml")
			return nil, nil, nil
		}

		// Get GCP ADC token source.
		var adcErr error
		tokenSource, adcErr = google.DefaultTokenSource(context.Background(),
			"https://www.googleapis.com/auth/cloud-platform")
		if adcErr != nil {
			slog.Error("failed to get GCP credentials — run 'candela auth login'", "error", adcErr)
			return nil, nil, nil
		}
	}

	// Resolve AWS credentials if needed.
	var awsProvider *cloudauth.AWSProvider
	if needsAWS {
		awsRegion := cfg.AWS.Region
		if awsRegion == "" {
			awsRegion = "us-east-1"
		}
		awsProvider = cloudauth.NewAWSProvider(awsRegion, cfg.AWS.Profile)
		if !awsProvider.IsConfigured() {
			slog.Error("AWS credentials not found — run 'candela auth login --provider aws'")
			return nil, nil, nil
		}
	}

	// Build providers from config.
	var providers []proxy.Provider
	cloudModels := make(map[string]string)

	for _, lp := range cfg.Providers {
		p := proxy.Provider{Name: lp.Name}

		switch lp.Name {
		case "google", "gemini":
			p.Name = "gemini-oai"
			p.UpstreamURL = "https://generativelanguage.googleapis.com/v1beta/openai"
			p.TokenSource = tokenSource
		case "anthropic":
			p.UpstreamURL = proxy.VertexAIUpstreamURL(region)
			p.TokenSource = tokenSource
			ft := &proxy.AnthropicFormatTranslator{}
			if cfg.VertexAI.Anthropic.CachingMode != "" {
				ft.SetCachingMode(proxy.ParseCachingMode(cfg.VertexAI.Anthropic.CachingMode))
			}
			if cfg.VertexAI.Anthropic.CacheTTL != "" {
				ft.SetCacheTTL(proxy.ParseCacheTTL(cfg.VertexAI.Anthropic.CacheTTL))
			}
			p.FormatTranslator = ft
			p.PathRewriter = &proxy.VertexAIPathRewriter{
				ProjectID: project,
				Region:    region,
			}
		case "anthropic-direct":
			// Native Anthropic Messages API passthrough — client provides its own
			// API key via x-api-key or Authorization header. No ADC, no Vertex AI.
			p.UpstreamURL = "https://api.anthropic.com"
			// Client manages auth, not ADC.
		case "gemini-direct":
			// Native Google Generative Language API passthrough — client provides
			// its own API key via ?key= parameter. No ADC, no Vertex AI.
			// Mirrors anthropic-direct for API-key-authenticated Gemini access.
			p.Name = "google"
			p.UpstreamURL = "https://generativelanguage.googleapis.com"
			p.TokenSource = nil // Client manages auth via API key, not ADC.
		case "anthropic-vertex":
			// Native Anthropic Messages API routed via Vertex AI rawPredict.
			// Candela injects GCP ADC auth — no client API key needed.
			p.UpstreamURL = proxy.VertexAIUpstreamURL(region)
			p.TokenSource = tokenSource
			p.PathRewriter = &proxy.VertexAIPathRewriter{
				ProjectID: project,
				Region:    region,
			}
		case "gemini-vertex":
			// Native Gemini API routed via Vertex AI publisher endpoint.
			// No format translation — client speaks native Gemini (generateContent).
			// Supports thought_signature passthrough for Gemini 3.x thinking models.
			p.UpstreamURL = proxy.VertexAIUpstreamURL(region)
			p.TokenSource = tokenSource
			p.PathRewriter = &proxy.VertexAIGooglePathRewriter{
				ProjectID: project,
				Region:    region,
			}
		case "anthropic-bedrock":
			// Anthropic Claude via AWS Bedrock — uses SigV4 request signing.
			// Candela handles AWS auth — no client API key needed.
			// For Claude Code: ANTHROPIC_BASE_URL=http://localhost:8181/proxy/anthropic-bedrock
			awsRegion := cfg.AWS.Region
			if awsRegion == "" {
				awsRegion = "us-east-1"
			}
			p.UpstreamURL = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", awsRegion)
			awsCfg, awsErr := awsProvider.AWSConfig(context.Background())
			if awsErr != nil {
				slog.Error("failed to load AWS config for Bedrock", "error", awsErr)
				continue
			}
			p.RequestSigner = &proxy.SigV4Signer{
				Region:      awsRegion,
				Service:     "bedrock",
				Credentials: awsCfg.Credentials,
			}
			p.PathRewriter = &proxy.BedrockPathRewriter{}
		case "mistral":
			// Mistral via Vertex AI rawPredict (publisher: mistralai).
			p.UpstreamURL = proxy.VertexAIUpstreamURL(region)
			p.TokenSource = tokenSource
			p.PathRewriter = &proxy.VertexAIMaaSPathRewriter{
				ProjectID: project,
				Region:    region,
				Publisher: "mistralai",
			}
		case "deepseek":
			// DeepSeek via Vertex AI OpenAI-compat endpoint (global).
			p.UpstreamURL = proxy.VertexAIUpstreamURL("global")
			p.TokenSource = tokenSource
			p.PathRewriter = &proxy.VertexAIGeminiOAIPathRewriter{
				ProjectID: project,
				Region:    "global",
			}
		case "qwen":
			// Qwen via Vertex AI OpenAI-compat endpoint (global).
			p.UpstreamURL = proxy.VertexAIUpstreamURL("global")
			p.TokenSource = tokenSource
			p.PathRewriter = &proxy.VertexAIGeminiOAIPathRewriter{
				ProjectID: project,
				Region:    "global",
			}
		case "meta":
			// Meta Llama via Vertex AI OpenAI-compat endpoint (us-east5).
			p.UpstreamURL = proxy.VertexAIUpstreamURL("us-east5")
			p.TokenSource = tokenSource
			p.PathRewriter = &proxy.VertexAIGeminiOAIPathRewriter{
				ProjectID: project,
				Region:    "us-east5",
			}
		case "xai":
			// xAI Grok via Vertex AI OpenAI-compat endpoint (global).
			p.UpstreamURL = proxy.VertexAIUpstreamURL("global")
			p.TokenSource = tokenSource
			p.PathRewriter = &proxy.VertexAIGeminiOAIPathRewriter{
				ProjectID: project,
				Region:    "global",
			}
		default:
			slog.Warn("unknown provider — skipping", "name", lp.Name)
			continue
		}

		providers = append(providers, p)
		for _, m := range lp.Models {
			cloudModels[m] = p.Name
		}
	}

	if len(providers) == 0 {
		return nil, nil, nil
	}

	calc := costcalc.New()
	cloudProxy, err := proxy.New(proxy.Config{
		Providers:           providers,
		ProjectID:           "local",
		MaxRequestCost:      cfg.MaxRequestCost,
		DailyLimits:         cfg.DailyLimits,
		MaxContentLen:       cfg.MaxContentLen,
		MaxRequestBodyBytes: cfg.maxRequestBodyBytes(),
	}, submitter, calc)
	if err != nil {
		slog.Error("invalid proxy configuration", "error", err)
		return nil, nil, nil
	}

	var names []string
	for _, p := range providers {
		names = append(names, p.Name)
	}
	slog.Info("☁️ direct cloud providers enabled", "providers", names, "models", len(cloudModels))
	return cloudProxy, cloudModels, calc
}
