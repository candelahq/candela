package cloudauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func makeFakeJWT(claims map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	body, _ := json.Marshal(claims)
	return hdr + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func TestOIDCLoginRefreshAndTokenTypeAutoSelection(t *testing.T) {
	var refreshCount atomic.Int32
	accessWithEmail := false

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":                 srv.URL,
				"authorization_endpoint": srv.URL + "/authorize",
				"token_endpoint":         srv.URL + "/token",
			})
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			exp := time.Now().UTC().Add(10 * time.Minute).Unix()
			if r.Form.Get("grant_type") == "authorization_code" {
				if r.Form.Get("code") != "code-1" || r.Form.Get("code_verifier") == "" {
					http.Error(w, "bad code", http.StatusBadRequest)
					return
				}
				atClaims := map[string]any{"sub": "u1", "exp": exp}
				if accessWithEmail {
					atClaims["email"] = "dev@example.com"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  makeFakeJWT(atClaims),
					"id_token":      makeFakeJWT(map[string]any{"sub": "u1", "email": "dev@example.com", "exp": exp}),
					"refresh_token": "rt-1",
					"expires_in":    600,
					"token_type":    "Bearer",
				})
				return
			}
			if r.Form.Get("grant_type") == "refresh_token" {
				n := refreshCount.Add(1)
				if r.Form.Get("refresh_token") != "rt-1" {
					http.Error(w, "bad refresh", http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  makeFakeJWT(map[string]any{"sub": "u1", "email": "dev@example.com", "exp": exp, "v": n}),
					"id_token":      makeFakeJWT(map[string]any{"sub": "u1", "email": "dev@example.com", "exp": exp, "v": n}),
					"refresh_token": "rt-2",
					"expires_in":    600,
					"token_type":    "Bearer",
				})
				return
			}
			http.Error(w, "unsupported grant", http.StatusBadRequest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	storePath := filepath.Join(t.TempDir(), "oidc-tokens.json")
	cfg := OIDCConfig{
		Issuer:   srv.URL,
		ClientID: "candela-cli",
	}

	var buf bytes.Buffer
	entry, err := OIDCLoginWithOptions(context.Background(), cfg, OIDCLoginOptions{
		HTTPClient: srv.Client(),
		StorePath:  storePath,
		Output:     &buf,
		OpenBrowser: func(authURL string) error {
			u, err := url.Parse(authURL)
			if err != nil {
				return err
			}
			if u.Query().Get("code_challenge_method") != "S256" {
				t.Errorf("expected S256 code_challenge_method")
			}
			cb := u.Query().Get("redirect_uri") + "?code=code-1&state=" + url.QueryEscape(u.Query().Get("state"))
			go func() {
				resp, gErr := http.Get(cb) // #nosec G107 -- local test callback server
				if gErr == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OIDCLogin failed: %v", err)
	}
	if entry.Email != "dev@example.com" || entry.RefreshToken != "rt-1" {
		t.Fatalf("unexpected entry: %+v", entry)
	}

	info, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("stat store: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("store mode = %o, want 0600", info.Mode().Perm())
	}

	// Auto mode picks id_token when access_token lacks email claim.
	ts := NewOIDCTokenSourceWithOptions(cfg, srv.Client(), storePath)
	tok, err := ts.Token()
	if err != nil {
		t.Fatalf("Token() failed: %v", err)
	}
	if jwtClaimString(tok.AccessToken, "email") != "dev@example.com" {
		t.Fatalf("expected auto mode to select id_token carrying email claim")
	}

	// Force expiry of cached tokens to verify refresh + rotation persistence.
	m, _ := loadOIDCTokenMap(storePath)
	m[oidcEntryKey(cfg)].ExpiresAt = time.Now().UTC().Add(-time.Minute)
	m[oidcEntryKey(cfg)].IDTokenExpiresAt = time.Now().UTC().Add(-time.Minute)
	if err := saveOIDCTokenMap(storePath, m); err != nil {
		t.Fatal(err)
	}

	tok2, err := ts.Token()
	if err != nil {
		t.Fatalf("refreshed Token() failed: %v", err)
	}
	if refreshCount.Load() != 1 {
		t.Fatalf("expected 1 refresh call, got %d", refreshCount.Load())
	}
	if jwtClaimString(tok2.AccessToken, "email") != "dev@example.com" {
		t.Fatalf("refreshed token missing email claim")
	}
	m2, _ := loadOIDCTokenMap(storePath)
	if m2[oidcEntryKey(cfg)].RefreshToken != "rt-2" {
		t.Fatalf("expected rotated refresh token rt-2 to be persisted, got %q", m2[oidcEntryKey(cfg)].RefreshToken)
	}

	// Auto mode prefers access_token when it carries email.
	atWithEmail := makeFakeJWT(map[string]any{"email": "access@example.com", "exp": time.Now().Add(time.Hour).Unix()})
	idTok := makeFakeJWT(map[string]any{"email": "id@example.com", "exp": time.Now().Add(time.Hour).Unix()})
	selected, _ := selectOIDCBearerToken(&OIDCTokenEntry{AccessToken: atWithEmail, IDToken: idTok}, OIDCTokenTypeAuto)
	if selected != atWithEmail {
		t.Fatal("expected auto mode to prefer access_token when it contains email claim")
	}

	// Status & Logout.
	status, err := OIDCStatusWithPath(cfg, storePath)
	if err != nil || !status.Valid || status.Account != "dev@example.com" {
		t.Fatalf("unexpected status: %+v err=%v", status, err)
	}
	if err := OIDCLogoutWithPath(cfg, storePath); err != nil {
		t.Fatalf("logout failed: %v", err)
	}
	status, err = OIDCStatusWithPath(cfg, storePath)
	if err != nil || status.Valid {
		t.Fatalf("expected invalid status after logout, got %+v err=%v", status, err)
	}
}
