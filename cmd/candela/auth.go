package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/candelahq/candela/pkg/cloudauth"
)

type authFlags struct {
	provider     string
	remote       string
	name         string
	issuer       string
	clientID     string
	tokenType    string
	redirectPort int
	scopes       []string
}

// handleAuth dispatches auth subcommands.
func handleAuth(args []string) {
	sub := ""
	var flags authFlags

	var remaining []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--provider" && i+1 < len(args):
			flags.provider = strings.ToLower(strings.TrimSpace(args[i+1]))
			i++
		case args[i] == "--remote" && i+1 < len(args):
			flags.remote = strings.TrimSpace(args[i+1])
			i++
		case args[i] == "--name" && i+1 < len(args):
			flags.name = strings.TrimSpace(args[i+1])
			i++
		case args[i] == "--issuer" && i+1 < len(args):
			flags.issuer = strings.TrimSpace(args[i+1])
			i++
		case args[i] == "--client-id" && i+1 < len(args):
			flags.clientID = strings.TrimSpace(args[i+1])
			i++
		case args[i] == "--token-type" && i+1 < len(args):
			flags.tokenType = strings.TrimSpace(args[i+1])
			i++
		case args[i] == "--redirect-port" && i+1 < len(args):
			p, err := strconv.Atoi(args[i+1])
			if err != nil || p < 0 || p > 65535 {
				_, _ = fmt.Fprintf(os.Stderr, "error: invalid --redirect-port %q\n", args[i+1])
				os.Exit(1)
			}
			flags.redirectPort = p
			i++
		case args[i] == "--scopes" && i+1 < len(args):
			for _, s := range strings.Split(args[i+1], ",") {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					flags.scopes = append(flags.scopes, trimmed)
				}
			}
			i++
		default:
			remaining = append(remaining, args[i])
		}
	}
	if len(remaining) > 0 {
		sub = remaining[0]
	}

	switch sub {
	case "login":
		cmdAuthLogin(flags)
	case "status":
		cmdAuthStatus(flags)
	case "token":
		cmdAuthToken(flags)
	case "logout":
		cmdAuthLogout(flags)
	default:
		_, _ = fmt.Fprintf(os.Stderr, `candela auth — manage Candela & cloud credentials

Usage:
  candela auth login                          Login (auto-detects candela/oidc/gcp/aws from config)
  candela auth login --provider candela       Login via Candela server BFF (mints revocable CLI token)
  candela auth login --provider oidc          Login via generic OIDC PKCE (uses oidc.* config or flags)
  candela auth login --provider gcp           Login to GCP via browser
  candela auth login --provider aws           Login to AWS (SSO or validates keys)
  candela auth logout [--provider candela|oidc] [--remote URL]
                                              Revoke and remove stored CLI/OIDC credentials
  candela auth status                         Show credential status (CLI tokens, OIDC, cloud providers)
  candela auth token [--provider candela|oidc|gcp|aws]
                                              Print a fresh bearer token (for piping)

Flags:
  --remote URL           Remote Candela server URL (overrides config remote)
  --name LABEL           Human-readable token label for --provider candela (default: cli@<hostname>)
  --issuer URL           OIDC issuer URL for --provider oidc (overrides config oidc.issuer)
  --client-id ID         OIDC client ID for --provider oidc (overrides config oidc.client_id)
  --token-type TYPE      OIDC bearer token selection: auto (default), id_token, access_token
  --redirect-port PORT   Loopback callback port for --provider oidc (default: 0 ephemeral)
  --scopes s1,s2,...     Comma-separated OIDC scopes (default: openid,email,profile,offline_access)

Cloud providers: %v
`, cloudauth.Names())
		if sub != "" {
			os.Exit(1)
		}
	}
}

func loadAuthConfig() *Config {
	cfg, err := loadConfig("")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if cfg == nil {
		return &Config{}
	}
	return cfg
}

func mergeOIDCFlags(cfg *Config, flags authFlags) cloudauth.OIDCConfig {
	oidcCfg := cfg.OIDC
	if flags.issuer != "" {
		oidcCfg.Issuer = flags.issuer
	}
	if flags.clientID != "" {
		oidcCfg.ClientID = flags.clientID
	}
	if flags.tokenType != "" {
		oidcCfg.TokenType = flags.tokenType
	}
	if flags.redirectPort > 0 {
		oidcCfg.RedirectPort = flags.redirectPort
	}
	if len(flags.scopes) > 0 {
		oidcCfg.Scopes = flags.scopes
	}
	return oidcCfg
}

// resolveProvider determines which cloud auth provider to use.
// Priority: explicit --provider flag > config file inference > interactive prompt.
func resolveProvider(providerName string) cloudauth.Provider {
	if providerName != "" {
		p, err := cloudauth.Get(providerName)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
			_, _ = fmt.Fprintf(os.Stderr, "Available providers: %v\n", cloudauth.Names())
			os.Exit(1)
		}
		return p
	}

	cfg := loadAuthConfig()
	inferred := inferAuthProviders(cfg)

	switch len(inferred) {
	case 0:
		return promptForProvider()
	case 1:
		p, err := cloudauth.Get(inferred[0])
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return p
	default:
		return promptForProviderFrom(inferred)
	}
}

func promptForProvider() cloudauth.Provider {
	return promptForProviderFrom(cloudauth.Names())
}

func promptForProviderFrom(names []string) cloudauth.Provider {
	if len(names) == 0 {
		_, _ = fmt.Fprintf(os.Stderr, "error: no cloud auth providers available\n")
		os.Exit(1)
	}

	descriptions := map[string]string{
		"gcp": "Google Cloud Platform",
		"aws": "Amazon Web Services",
	}

	fmt.Println("\nSelect a cloud provider to authenticate:")
	for i, name := range names {
		desc := descriptions[name]
		if desc == "" {
			desc = name
		}
		fmt.Printf("  %d. %s — %s\n", i+1, name, desc)
	}

	fmt.Printf("\nChoice [1]: ")
	var input string
	_, _ = fmt.Scanln(&input)

	choice := 0
	if input != "" {
		var n int
		if _, err := fmt.Sscanf(input, "%d", &n); err == nil && n >= 1 && n <= len(names) {
			choice = n - 1
		} else {
			_, _ = fmt.Fprintf(os.Stderr, "error: invalid choice %q\n", input)
			os.Exit(1)
		}
	}

	p, err := cloudauth.Get(names[choice])
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	return p
}

// inferAuthProviders reads the config and returns which cloud auth providers
// are needed based on the configured proxy providers.
func inferAuthProviders(cfg *Config) []string {
	needsGCP := false
	needsAWS := false

	for _, lp := range cfg.Providers {
		switch lp.Name {
		case "google", "gemini", "anthropic", "anthropic-vertex":
			needsGCP = true
		case "anthropic-bedrock":
			needsAWS = true
		}
	}

	var result []string
	if needsGCP {
		result = append(result, "gcp")
	}
	if needsAWS {
		result = append(result, "aws")
	}
	return result
}

func inferDefaultLoginMode(cfg *Config, flags authFlags) string {
	if flags.provider != "" {
		return flags.provider
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.AuthMode))
	if mode == "candela" || mode == "oidc" {
		return mode
	}
	if mode == "gcp" {
		return "gcp"
	}
	remote := cfg.Remote
	if flags.remote != "" {
		remote = flags.remote
	}
	if normalizeRemoteURL(remote) != "" && len(cfg.Providers) == 0 {
		oidcCfg := mergeOIDCFlags(cfg, flags)
		if oidcCfg.Issuer != "" && oidcCfg.ClientID != "" {
			return "oidc"
		}
		if cfg.IAPServiceAccount == "" {
			return "candela"
		}
	}
	return ""
}

// cmdAuthLogin performs the interactive login flow via candela BFF, OIDC PKCE, or cloud provider.
func cmdAuthLogin(flags authFlags) {
	cfg := loadAuthConfig()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	switch inferDefaultLoginMode(cfg, flags) {
	case "candela":
		remote := cfg.Remote
		if flags.remote != "" {
			remote = flags.remote
		}
		cred, err := loginCandelaCLI(ctx, remote, flags.name, cliLoginOptions{})
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("\n✅ Logged in to %s as %s\n", cred.Remote, cred.Email)
		fmt.Printf("   Token: %s... (%s, expires %s)\n", cred.TokenPrefix, cred.Name, cred.ExpiresAt.Format(time.RFC3339))
		if isProxyRunning() {
			fmt.Println("   Tip: restart the local proxy if it was already running: candela restart")
		}
		return

	case "oidc":
		oidcCfg := mergeOIDCFlags(cfg, flags)
		entry, err := cloudauth.OIDCLogin(ctx, oidcCfg)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		account := entry.Email
		if account == "" {
			account = entry.ClientID
		}
		fmt.Printf("\n✅ Logged in via OIDC (%s) as %s\n", entry.Issuer, account)
		if entry.RefreshToken != "" {
			fmt.Println("   Refresh token cached for automatic renewal.")
		} else {
			fmt.Println("   Warning: IdP did not return a refresh token (ensure offline_access is enabled).")
		}
		return
	}

	provider := resolveProvider(flags.provider)
	if err := provider.Login(ctx); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	postLoginSetup(provider.Name())
}

// cmdAuthLogout revokes/removes stored CLI or OIDC credentials.
func cmdAuthLogout(flags authFlags) {
	cfg := loadAuthConfig()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	target := flags.provider
	if target == "" {
		mode := strings.ToLower(strings.TrimSpace(cfg.AuthMode))
		switch mode {
		case "candela", "oidc":
			target = mode
		default:
			if hasCLICredential(cfg.Remote) || flags.remote != "" {
				target = "candela"
			} else if cfg.OIDC.Issuer != "" && cfg.OIDC.ClientID != "" {
				target = "oidc"
			} else {
				target = "candela"
			}
		}
	}

	switch target {
	case "candela":
		remote := cfg.Remote
		if flags.remote != "" {
			remote = flags.remote
		}
		if err := logoutCandelaCLI(ctx, remote, nil, ""); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Logged out of Candela (%s)\n", normalizeRemoteURL(remote))
	case "oidc":
		oidcCfg := mergeOIDCFlags(cfg, flags)
		if err := cloudauth.OIDCLogout(oidcCfg); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Removed cached OIDC session (%s)\n", strings.TrimRight(oidcCfg.Issuer, "/"))
	default:
		_, _ = fmt.Fprintf(os.Stderr, "error: logout supports --provider candela or oidc (got %q)\n", target)
		os.Exit(1)
	}
}

// postLoginSetup persists the provider to config and restarts the proxy if running.
func postLoginSetup(providerName string) {
	changed, err := upsertConfigProvider(providerName)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "warning: could not update config: %v\n", err)
		return
	}

	if changed {
		path := configFilePath()
		fmt.Printf("\n📝 Added provider to %s\n", path)
	}

	if isProxyRunning() {
		if changed {
			fmt.Print("\n🔄 Candela proxy is running. Restart to apply new config? [Y/n] ")
		} else {
			fmt.Print("\n🔄 Candela proxy is running. Restart to pick up fresh credentials? [Y/n] ")
		}
		var input string
		_, _ = fmt.Scanln(&input)
		if input == "" || input == "y" || input == "Y" || input == "yes" {
			restartProxy()
		}
	}
}

func isProxyRunning() bool {
	pidPath := pidFilePath()
	if pidPath == "" {
		return false
	}
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return false
	}
	var pid int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); err != nil || pid == 0 {
		return false
	}
	return processRunning(pid)
}

func restartProxy() {
	fmt.Println("Stopping proxy...")
	cmdStop()
	fmt.Println("Starting proxy...")
	cmdStart()
}

// cmdAuthStatus displays credential status for Candela CLI tokens, OIDC, and cloud providers.
func cmdAuthStatus(flags authFlags) {
	ctx := context.Background()
	cfg := loadAuthConfig()
	providerName := flags.provider

	if providerName == "" || providerName == "candela" {
		creds, err := loadAllCLICredentials("")
		if err != nil {
			fmt.Printf("● candela: error: %v\n", err)
		} else if len(creds) == 0 {
			if providerName == "candela" {
				fmt.Println("● candela: ❌ not configured")
				fmt.Println("  Run: candela auth login --provider candela")
			}
		} else {
			for _, cred := range creds {
				if flags.remote != "" && normalizeRemoteURL(flags.remote) != cred.Remote {
					continue
				}
				expiresIn := time.Until(cred.ExpiresAt)
				if !cred.ExpiresAt.IsZero() && expiresIn <= 0 {
					fmt.Printf("● candela (%s): ❌ expired (%s)\n", cred.Remote, cred.Email)
					fmt.Println("  Run: candela auth login --provider candela")
				} else {
					expiryStr := ""
					if !cred.ExpiresAt.IsZero() {
						expiryStr = fmt.Sprintf(" (expires in %s)", cloudauth.FormatDuration(expiresIn))
					}
					fmt.Printf("● candela (%s): ✅ %s [%s]%s\n", cred.Remote, cred.Email, cred.TokenPrefix, expiryStr)
				}
			}
		}
		if providerName == "candela" {
			return
		}
	}

	oidcCfg := mergeOIDCFlags(cfg, flags)
	if providerName == "oidc" || (providerName == "" && oidcCfg.Issuer != "" && oidcCfg.ClientID != "") {
		status, err := cloudauth.OIDCStatus(oidcCfg)
		if err != nil {
			fmt.Printf("● oidc: error: %v\n", err)
		} else if !status.Valid {
			fmt.Println("● oidc: ❌ not configured")
			fmt.Println("  Run: candela auth login --provider oidc")
		} else {
			expiryStr := ""
			if status.ExpiresIn > 0 {
				expiryStr = fmt.Sprintf(" (expires in %s)", cloudauth.FormatDuration(status.ExpiresIn))
			}
			account := status.Account
			if account == "" {
				account = oidcCfg.ClientID
			}
			fmt.Printf("● oidc: ✅ %s%s\n", account, expiryStr)
			fmt.Printf("  path: %s\n", status.FilePath)
		}
		if providerName == "oidc" {
			return
		}
	}

	var providers []cloudauth.Provider
	if providerName != "" {
		p, err := cloudauth.Get(providerName)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		providers = []cloudauth.Provider{p}
	} else {
		providers = cloudauth.All()
	}

	for _, p := range providers {
		status, err := p.Status(ctx)
		if err != nil {
			fmt.Printf("● %s: error: %v\n", p.Name(), err)
			continue
		}

		if !status.Valid {
			fmt.Printf("● %s: ❌ not configured\n", status.Provider)
			fmt.Printf("  Run: candela auth login --provider %s\n", status.Provider)
		} else {
			expiryStr := ""
			if status.ExpiresIn > 0 {
				expiryStr = fmt.Sprintf(" (expires in %s)", cloudauth.FormatDuration(status.ExpiresIn))
			}
			fmt.Printf("● %s: ✅ %s%s\n", status.Provider, status.Account, expiryStr)
			fmt.Printf("  path: %s\n", status.FilePath)
		}
	}
}

// cmdAuthToken refreshes and prints a fresh bearer token (for piping).
func cmdAuthToken(flags authFlags) {
	cfg := loadAuthConfig()
	target := flags.provider
	if target == "" {
		target = inferDefaultLoginMode(cfg, flags)
	}

	switch target {
	case "candela":
		remote := cfg.Remote
		if flags.remote != "" {
			remote = flags.remote
		}
		tok, err := newCLITokenSource(remote, "").Token()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		fmt.Print(tok.AccessToken)
		return

	case "oidc":
		oidcCfg := mergeOIDCFlags(cfg, flags)
		tok, err := cloudauth.NewOIDCTokenSource(oidcCfg).Token()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		fmt.Print(tok.AccessToken)
		return
	}

	provider := resolveProvider(flags.provider)

	if provider.Name() == "aws" {
		ctx := context.Background()
		status, err := provider.Status(ctx)
		if err != nil || !status.Valid {
			_, _ = fmt.Fprintf(os.Stderr, "error: AWS credentials not valid — run: candela auth login --provider aws\n")
			os.Exit(1)
		}
		fmt.Printf("# AWS uses SigV4 request signing, not Bearer tokens.\n")
		fmt.Printf("# Identity: %s\n", status.Account)
		if status.ExpiresIn > 0 {
			fmt.Printf("# Expires in: %s\n", cloudauth.FormatDuration(status.ExpiresIn))
		}
		return
	}

	path, err := cloudauth.ADCPath()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	creds, err := cloudauth.ReadADC(path)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: no credentials found — run: candela auth login --provider gcp\n")
		os.Exit(1)
	}

	token, err := cloudauth.RefreshFromADC(creds)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: failed to refresh token: %v\n", err)
		os.Exit(1)
	}

	fmt.Print(token.AccessToken)
}
