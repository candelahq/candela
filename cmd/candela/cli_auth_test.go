package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/cloudauth"
	"golang.org/x/oauth2"
	"google.golang.org/api/idtoken"
)

func TestCLILoginLogoutAndTokenSource(t *testing.T) {
	var revoked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/auth/cli-token":
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["code"] != "code-abc" || len(req["code_verifier"]) < 43 {
				http.Error(w, "bad exchange", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":        "cnd_cli_testtoken1234567890",
				"id":           "tok-id-1",
				"token_prefix": "cnd_cli_testtoke",
				"name":         req["name"],
				"email":        "dev@example.com",
				"expires_at":   time.Now().UTC().Add(24 * time.Hour),
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/cli-tokens/tok-id-1":
			if r.Header.Get("Authorization") != "Bearer cnd_cli_testtoken1234567890" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			revoked.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"revoked": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	storePath := filepath.Join(t.TempDir(), "credentials.json")
	var out bytes.Buffer
	cred, err := loginCandelaCLI(context.Background(), srv.URL+"/", "laptop", cliLoginOptions{
		HTTPClient: srv.Client(),
		StorePath:  storePath,
		Output:     &out,
		OpenBrowser: func(loginURL string) error {
			u, err := url.Parse(loginURL)
			if err != nil {
				return err
			}
			if u.Path != "/auth/cli-login" {
				t.Errorf("unexpected login path: %s", u.Path)
			}
			cb := u.Query().Get("redirect_uri") + "?code=code-abc&state=" + url.QueryEscape(u.Query().Get("state"))
			go func() {
				resp, gErr := http.Get(cb) // #nosec G107 -- local test callback
				if gErr == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("loginCandelaCLI failed: %v", err)
	}
	if cred.Token != "cnd_cli_testtoken1234567890" || cred.Email != "dev@example.com" {
		t.Fatalf("unexpected cred: %+v", cred)
	}

	info, err := os.Stat(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials mode = %o, want 0600", info.Mode().Perm())
	}

	tok, err := newCLITokenSource(srv.URL, storePath).Token()
	if err != nil {
		t.Fatalf("cliTokenSource.Token failed: %v", err)
	}
	if tok.AccessToken != "cnd_cli_testtoken1234567890" {
		t.Fatalf("unexpected access token: %q", tok.AccessToken)
	}

	// Expired token yields actionable error.
	m, _ := loadCLICredentialsMap(storePath)
	m[normalizeRemoteURL(srv.URL)].ExpiresAt = time.Now().UTC().Add(-time.Minute)
	_ = saveCLICredentialsMap(storePath, m)
	if _, err := newCLITokenSource(srv.URL, storePath).Token(); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired error, got %v", err)
	}

	if err := logoutCandelaCLI(context.Background(), srv.URL, srv.Client(), storePath); err != nil {
		t.Fatalf("logoutCandelaCLI failed: %v", err)
	}
	if !revoked.Load() {
		t.Fatal("expected logout to call DELETE /api/v1/cli-tokens/tok-id-1")
	}
	remaining, _ := loadCLICredential(srv.URL, storePath)
	if remaining != nil {
		t.Fatalf("expected credential to be deleted after logout, got %+v", remaining)
	}
}

func TestResolveAuthStrategyPrecedence(t *testing.T) {
	tmp := t.TempDir()
	cliPath := filepath.Join(tmp, "credentials.json")
	oidcPath := filepath.Join(tmp, "oidc-tokens.json")
	remote := "https://candela.example.com"

	_ = saveCLICredentialsMap(cliPath, map[string]*StoredCLICredential{
		remote: {
			Remote:    remote,
			Token:     "cnd_cli_abc",
			ExpiresAt: time.Now().UTC().Add(time.Hour),
		},
	})

	noopID := func(context.Context, string, ...idtoken.ClientOption) (oauth2.TokenSource, error) {
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "id-tok"}), nil
	}
	noopDef := func(context.Context, ...string) (oauth2.TokenSource, error) {
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "adc-tok"}), nil
	}

	// 1. Auto prefers stored CLI token even if OIDC is configured.
	cfg := &Config{
		Remote: remote,
		OIDC:   cloudauth.OIDCConfig{Issuer: "https://idp.example.com", ClientID: "candela-cli"},
	}
	res, err := resolveAuthStrategyWithStores(context.Background(), cfg, noopID, noopDef, cliPath, oidcPath)
	if err != nil || res.strategy != strategyCLIToken {
		t.Fatalf("expected strategyCLIToken, got %v err=%v", res, err)
	}

	// 2. Explicit auth_mode=oidc overrides stored CLI token.
	cfg.AuthMode = "oidc"
	res, err = resolveAuthStrategyWithStores(context.Background(), cfg, noopID, noopDef, cliPath, oidcPath)
	if err != nil || res.strategy != strategyOIDC {
		t.Fatalf("expected strategyOIDC, got %v err=%v", res, err)
	}

	// 3. Auto with no stored CLI token selects OIDC when configured.
	emptyCLI := filepath.Join(tmp, "empty-creds.json")
	cfg.AuthMode = ""
	res, err = resolveAuthStrategyWithStores(context.Background(), cfg, noopID, noopDef, emptyCLI, oidcPath)
	if err != nil || res.strategy != strategyOIDC {
		t.Fatalf("expected strategyOIDC when no CLI token stored, got %v err=%v", res, err)
	}

	// 4. Empty audience with no CLI token and no OIDC falls back cleanly to user-adc.
	cfg.OIDC = cloudauth.OIDCConfig{}
	res, err = resolveAuthStrategyWithStores(context.Background(), cfg, noopID, noopDef, emptyCLI, oidcPath)
	if err != nil || res.strategy != strategyUserADC {
		t.Fatalf("expected strategyUserADC with empty audience, got %v err=%v", res, err)
	}

	// 5. Explicit auth_mode=gcp bypasses stored CLI token.
	cfg.AuthMode = "gcp"
	cfg.Audience = "aud-123"
	res, err = resolveAuthStrategyWithStores(context.Background(), cfg, noopID, noopDef, cliPath, oidcPath)
	if err != nil || res.strategy != strategyDirectIDToken {
		t.Fatalf("expected strategyDirectIDToken when auth_mode=gcp, got %v err=%v", res, err)
	}
}
