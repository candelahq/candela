package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

type memCLITokenStore struct {
	mu     sync.Mutex
	tokens map[string]*storage.CLIToken    // by ID
	byHash map[string]*storage.CLIToken    // by TokenHash
	codes  map[string]*storage.CLIAuthCode // by CodeHash
}

func newMemCLITokenStore() *memCLITokenStore {
	return &memCLITokenStore{
		tokens: make(map[string]*storage.CLIToken),
		byHash: make(map[string]*storage.CLIToken),
		codes:  make(map[string]*storage.CLIAuthCode),
	}
}

func (m *memCLITokenStore) CreateCLIToken(_ context.Context, tok *storage.CLIToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *tok
	m.tokens[cp.ID] = &cp
	m.byHash[cp.TokenHash] = &cp
	return nil
}

func (m *memCLITokenStore) GetCLIToken(_ context.Context, tokenHash string) (*storage.CLIToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tok, ok := m.byHash[tokenHash]
	if !ok {
		return nil, storage.ErrNotFound
	}
	if !time.Now().UTC().Before(tok.ExpiresAt) {
		delete(m.byHash, tokenHash)
		delete(m.tokens, tok.ID)
		return nil, storage.ErrNotFound
	}
	cp := *tok
	return &cp, nil
}

func (m *memCLITokenStore) GetCLITokenByID(_ context.Context, id string) (*storage.CLIToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tok, ok := m.tokens[id]
	if !ok {
		return nil, storage.ErrNotFound
	}
	cp := *tok
	return &cp, nil
}

func (m *memCLITokenStore) ListCLITokens(_ context.Context, userID string) ([]*storage.CLIToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var out []*storage.CLIToken
	for _, tok := range m.tokens {
		if tok.UserID == userID && now.Before(tok.ExpiresAt) {
			cp := *tok
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (m *memCLITokenStore) TouchCLITokenLastUsed(_ context.Context, tokenHash string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if tok, ok := m.byHash[tokenHash]; ok {
		t := at.UTC()
		tok.LastUsedAt = &t
	}
	return nil
}

func (m *memCLITokenStore) DeleteCLIToken(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	tok, ok := m.tokens[id]
	if !ok {
		return storage.ErrNotFound
	}
	delete(m.tokens, id)
	delete(m.byHash, tok.TokenHash)
	return nil
}

func (m *memCLITokenStore) DeleteExpiredCLITokens(_ context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var n int64
	for id, tok := range m.tokens {
		if !now.Before(tok.ExpiresAt) {
			delete(m.tokens, id)
			delete(m.byHash, tok.TokenHash)
			n++
		}
	}
	return n, nil
}

func (m *memCLITokenStore) CreateCLIAuthCode(_ context.Context, code *storage.CLIAuthCode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *code
	m.codes[cp.CodeHash] = &cp
	return nil
}

func (m *memCLITokenStore) ConsumeCLIAuthCode(_ context.Context, codeHash string) (*storage.CLIAuthCode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.codes[codeHash]
	if !ok {
		return nil, storage.ErrNotFound
	}
	delete(m.codes, codeHash)
	if !time.Now().UTC().Before(rec.ExpiresAt) {
		return nil, storage.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}

func (m *memCLITokenStore) DeleteExpiredCLIAuthCodes(_ context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var n int64
	for h, rec := range m.codes {
		if !now.Before(rec.ExpiresAt) {
			delete(m.codes, h)
			n++
		}
	}
	return n, nil
}

func newTestBFFWithCLITokens(t *testing.T, users *memUserStore) (*BFFHandler, *memSessionStore, *memCLITokenStore, http.Handler) {
	t.Helper()
	sessions := newMemSessionStore()
	cliStore := newMemCLITokenStore()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	h := &BFFHandler{
		cfg: BFFConfig{
			Enabled:     true,
			Issuer:      "https://id.example.test",
			ClientID:    "candela",
			RedirectURL: "https://candela.example.test/auth/callback",
			CookieName:  defaultBFFCookieName,
			SessionTTL:  12 * time.Hour,
		},
		sessions:     sessions,
		users:        users,
		txSigningKey: deriveTxSigningKey("secret", &ClientKeyCredential{PrivateKey: priv}),
		txCookieName: "__Host-candela_oidc_tx",
		allowedOrgs:  map[string]bool{},
	}
	h.SetCLITokenStore(cliStore, 30*24*time.Hour)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	h.RegisterCLITokenRoutes(mux)
	mux.HandleFunc("/protected", func(w http.ResponseWriter, r *http.Request) {
		u := FromContext(r.Context())
		if u == nil {
			writeError(w, http.StatusUnauthorized, "no user")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       u.EffectiveID(),
			"email":    u.Email,
			"provider": u.Provider,
			"role":     u.Claims["role"],
		})
	})

	wrapped := ChainAuthMiddlewareWithOptions(mux, ChainMiddlewareOptions{
		UserStore:     users,
		SessionStore:  sessions,
		CLITokenStore: cliStore,
		CookieName:    defaultBFFCookieName,
		BFFEnabled:    true,
	})
	return h, sessions, cliStore, wrapped
}

func TestValidateLoopbackRedirectURI(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:54321/callback",
		"http://localhost:8080/callback",
		"http://[::1]:40000/callback",
	}
	for _, u := range valid {
		if _, err := ValidateLoopbackRedirectURI(u); err != nil {
			t.Errorf("expected valid redirect URI %q, got error: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"https://127.0.0.1:54321/callback",
		"http://evil.example.com:54321/callback",
		"http://127.0.0.1/callback",
		"http://127.0.0.1:54321/other",
		"http://127.0.0.1:54321/callback?foo=bar",
		"http://127.0.0.1:54321/callback#frag",
		"http://user:pass@127.0.0.1:54321/callback",
		"http://127.0.0.1:99999/callback",
	}
	for _, u := range invalid {
		if _, err := ValidateLoopbackRedirectURI(u); err == nil {
			t.Errorf("expected redirect URI %q to be rejected", u)
		}
	}
}

func TestSanitizeReturnToPreservesCLILoginQuery(t *testing.T) {
	target := "/auth/cli-login?redirect_uri=http%3A%2F%2F127.0.0.1%3A54321%2Fcallback&state=abc&code_challenge=xyz&code_challenge_method=S256"
	if got := sanitizeReturnTo(target); got != target {
		t.Fatalf("sanitizeReturnTo mangled cli-login return_to:\ngot:  %s\nwant: %s", got, target)
	}
	if got := sanitizeReturnTo("//evil.com/path"); got != "/" {
		t.Fatalf("expected protocol-relative URL to sanitize to /, got %q", got)
	}
}

func TestCLILoginExchangeAuthAndRevokeFlow(t *testing.T) {
	users := newMemUserStore()
	_ = users.CreateUser(context.Background(), &storage.UserRecord{
		ID:     "alice@example.com",
		Email:  "alice@example.com",
		Role:   storage.RoleDeveloper,
		Status: storage.StatusActive,
	})
	_ = users.CreateUser(context.Background(), &storage.UserRecord{
		ID:     "bob@example.com",
		Email:  "bob@example.com",
		Role:   storage.RoleDeveloper,
		Status: storage.StatusActive,
	})
	_ = users.CreateUser(context.Background(), &storage.UserRecord{
		ID:     "admin@example.com",
		Email:  "admin@example.com",
		Role:   storage.RoleAdmin,
		Status: storage.StatusActive,
	})

	_, sessions, _, handler := newTestBFFWithCLITokens(t, users)

	verifier, err := randomBase64URL(32)
	if err != nil {
		t.Fatal(err)
	}
	challenge := pkceS256(verifier)
	redirectURI := "http://127.0.0.1:54321/callback"
	loginPath := fmt.Sprintf("/auth/cli-login?redirect_uri=%s&state=st123&code_challenge=%s&code_challenge_method=S256&name=macbook",
		url.QueryEscape(redirectURI), url.QueryEscape(challenge))

	// 1. Unauthenticated /auth/cli-login redirects to /auth/login?return_to=...
	req := httptest.NewRequest(http.MethodGet, loginPath, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("unauth cli-login status = %d, want 302", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/auth/login?return_to=") {
		t.Fatalf("unexpected redirect location: %q", loc)
	}

	// 2. Authenticated /auth/cli-login issues single-use auth code.
	rawSess := "alice-session-token"
	_ = sessions.CreateSession(context.Background(), &storage.Session{
		IDHash:    HashSessionToken(rawSess),
		UserID:    "alice@example.com",
		Email:     "alice@example.com",
		Role:      storage.RoleDeveloper,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	req = httptest.NewRequest(http.MethodGet, loginPath, nil)
	req.AddCookie(&http.Cookie{Name: defaultBFFCookieName, Value: rawSess})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("auth cli-login status = %d, want 302 (body: %s)", rec.Code, rec.Body.String())
	}
	cbURL, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse callback url: %v", err)
	}
	if cbURL.Query().Get("state") != "st123" {
		t.Fatalf("state mismatch: %q", cbURL.Query().Get("state"))
	}
	code := cbURL.Query().Get("code")
	if code == "" {
		t.Fatal("missing authorization code")
	}

	// 3. Exchange with wrong verifier fails (and consumes the single-use code).
	badBody, _ := json.Marshal(map[string]string{
		"code":          code,
		"code_verifier": strings.Repeat("x", 48),
		"redirect_uri":  redirectURI,
	})
	req = httptest.NewRequest(http.MethodPost, "/auth/cli-token", bytes.NewReader(badBody))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong verifier status = %d, want 401", rec.Code)
	}

	// Replay with original verifier also fails because code was single-use.
	replayBody, _ := json.Marshal(map[string]string{
		"code":          code,
		"code_verifier": verifier,
		"redirect_uri":  redirectURI,
	})
	req = httptest.NewRequest(http.MethodPost, "/auth/cli-token", bytes.NewReader(replayBody))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed code status = %d, want 401", rec.Code)
	}

	// 4. Fresh login + valid PKCE exchange returns cnd_cli_* token.
	req = httptest.NewRequest(http.MethodGet, loginPath, nil)
	req.AddCookie(&http.Cookie{Name: defaultBFFCookieName, Value: rawSess})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	cbURL, _ = url.Parse(rec.Header().Get("Location"))
	code = cbURL.Query().Get("code")

	okBody, _ := json.Marshal(map[string]string{
		"code":          code,
		"code_verifier": verifier,
		"redirect_uri":  redirectURI,
	})
	req = httptest.NewRequest(http.MethodPost, "/auth/cli-token", bytes.NewReader(okBody))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid exchange status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var exResp struct {
		Token       string `json:"token"`
		ID          string `json:"id"`
		TokenPrefix string `json:"token_prefix"`
		Email       string `json:"email"`
		Name        string `json:"name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exResp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(exResp.Token, CLITokenPrefix) {
		t.Fatalf("token missing prefix %q: %q", CLITokenPrefix, exResp.Token)
	}
	if exResp.Email != "alice@example.com" || exResp.Name != "macbook" {
		t.Fatalf("unexpected token metadata: %+v", exResp)
	}

	// 5. Authenticate /protected and /auth/me with cnd_cli_* bearer token.
	req = httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+exResp.Token)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("protected status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var protResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &protResp)
	if protResp["provider"] != "cli-token" || protResp["email"] != "alice@example.com" {
		t.Fatalf("unexpected protected identity: %+v", protResp)
	}

	req = httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+exResp.Token)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/auth/me with cli token status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	// 6. List own tokens (must omit raw token and hash).
	req = httptest.NewRequest(http.MethodGet, "/api/v1/cli-tokens", nil)
	req.Header.Set("Authorization", "Bearer "+exResp.Token)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list tokens status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), exResp.Token) || strings.Contains(rec.Body.String(), HashSessionToken(exResp.Token)) {
		t.Fatal("list response leaked raw token or hash")
	}

	// 7. Bob cannot revoke Alice's token (403).
	bobSess := "bob-session"
	_ = sessions.CreateSession(context.Background(), &storage.Session{
		IDHash:    HashSessionToken(bobSess),
		UserID:    "bob@example.com",
		Email:     "bob@example.com",
		Role:      storage.RoleDeveloper,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/cli-tokens/"+exResp.ID, nil)
	req.AddCookie(&http.Cookie{Name: defaultBFFCookieName, Value: bobSess})
	req.Header.Set("Origin", "https://candela.example.test")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "candela.example.test"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "cannot revoke another user") {
		t.Fatalf("bob revoke alice status = %d body=%s, want 403 ownership denial", rec.Code, rec.Body.String())
	}

	// 7b. Self-service POST /api/v1/cli-tokens mints a named token.
	createBody, _ := json.Marshal(map[string]any{"name": "ci-script", "ttl_days": 7})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/cli-tokens", bytes.NewReader(createBody))
	req.Header.Set("Authorization", "Bearer "+exResp.Token)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("self-service create cli token status = %d, want 201 (body: %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), CLITokenPrefix) {
		t.Fatalf("self-service create response missing token prefix: %s", rec.Body.String())
	}

	// 8. Inactive user immediately gets 403.
	users.mu.Lock()
	users.users["alice@example.com"].Status = storage.StatusInactive
	users.mu.Unlock()
	req = httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+exResp.Token)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("inactive user cli token status = %d, want 403", rec.Code)
	}
	users.mu.Lock()
	users.users["alice@example.com"].Status = storage.StatusActive
	users.mu.Unlock()

	// 9. Admin can revoke Alice's token; Alice immediately gets 401.
	adminSess := "admin-session"
	_ = sessions.CreateSession(context.Background(), &storage.Session{
		IDHash:    HashSessionToken(adminSess),
		UserID:    "admin@example.com",
		Email:     "admin@example.com",
		Role:      storage.RoleAdmin,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/cli-tokens/"+exResp.ID, nil)
	req.AddCookie(&http.Cookie{Name: defaultBFFCookieName, Value: adminSess})
	req.Header.Set("Origin", "https://candela.example.test")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "candela.example.test"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin revoke status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+exResp.Token)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked cli token status = %d, want 401", rec.Code)
	}
}
