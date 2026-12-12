package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/candelahq/candela/pkg/storage"
)

type memSessionStore struct {
	mu       sync.Mutex
	sessions map[string]*storage.Session
}

func newMemSessionStore() *memSessionStore {
	return &memSessionStore{sessions: make(map[string]*storage.Session)}
}

func (m *memSessionStore) CreateSession(_ context.Context, sess *storage.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *sess
	m.sessions[sess.IDHash] = &cp
	return nil
}

func (m *memSessionStore) GetSession(_ context.Context, idHash string) (*storage.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[idHash]
	if !ok || time.Now().UTC().After(s.ExpiresAt) {
		return nil, storage.ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (m *memSessionStore) DeleteSession(_ context.Context, idHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, idHash)
	return nil
}

func (m *memSessionStore) DeleteExpiredSessions(context.Context) (int64, error) { return 0, nil }

type memUserStore struct {
	storage.UserStore
	mu          sync.Mutex
	users       map[string]*storage.UserRecord
	budgets     map[string]*storage.BudgetRecord
	touchCalled int
}

func newMemUserStore() *memUserStore {
	return &memUserStore{
		users:   make(map[string]*storage.UserRecord),
		budgets: make(map[string]*storage.BudgetRecord),
	}
}

func (m *memUserStore) CreateUser(_ context.Context, u *storage.UserRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	email := strings.ToLower(u.Email)
	if _, exists := m.users[email]; exists {
		return storage.ErrAlreadyExists
	}
	cp := *u
	cp.Email = email
	if cp.ID == "" {
		cp.ID = email
	}
	m.users[email] = &cp
	return nil
}

func (m *memUserStore) GetUser(_ context.Context, id string) (*storage.UserRecord, error) {
	return m.GetUserByEmail(context.Background(), id)
}

func (m *memUserStore) GetUserByEmail(_ context.Context, email string) (*storage.UserRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[strings.ToLower(email)]
	if !ok {
		return nil, storage.ErrNotFound
	}
	cp := *u
	return &cp, nil
}

func (m *memUserStore) DeleteUser(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.users, strings.ToLower(id))
	return nil
}

func (m *memUserStore) SetBudget(_ context.Context, b *storage.BudgetRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *b
	m.budgets[strings.ToLower(b.UserID)] = &cp
	return nil
}

func (m *memUserStore) TouchLastSeen(_ context.Context, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.touchCalled++
	return nil
}

func TestExtractRoleFromClaims(t *testing.T) {
	tests := []struct {
		name   string
		claims map[string]any
		claim  string
		value  string
		want   string
	}{
		{
			name:   "string claim match",
			claims: map[string]any{"role": "admin"},
			claim:  "role",
			value:  "admin",
			want:   storage.RoleAdmin,
		},
		{
			name:   "slice claim match",
			claims: map[string]any{"groups": []any{"dev", "platform-admin"}},
			claim:  "groups",
			value:  "platform-admin",
			want:   storage.RoleAdmin,
		},
		{
			name: "nested project roles map match (key = role)",
			claims: map[string]any{
				"urn:idp:iam:org:project:roles": map[string]any{
					"admin": map[string]any{"123456": "my-org"},
				},
			},
			claim: "urn:idp:iam:org:project:roles",
			value: "admin",
			want:  storage.RoleAdmin,
		},
		{
			name: "dot-separated nested path match",
			claims: map[string]any{
				"realm_access": map[string]any{
					"roles": []any{"viewer", "admin"},
				},
			},
			claim: "realm_access.roles",
			value: "admin",
			want:  storage.RoleAdmin,
		},
		{
			name:   "non-matching defaults to developer",
			claims: map[string]any{"roles": []any{"developer"}},
			claim:  "roles",
			value:  "admin",
			want:   storage.RoleDeveloper,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractRoleFromClaims(tc.claims, tc.claim, tc.value); got != tc.want {
				t.Errorf("ExtractRoleFromClaims = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseClientKeyAndMintAssertion_PKCS1AndPKCS8(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}

	pkcs1PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	})
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	pkcs8PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: pkcs8Bytes,
	})

	for _, tc := range []struct {
		name string
		pem  string
	}{
		{"PKCS1", string(pkcs1PEM)},
		{"PKCS8", string(pkcs8PEM)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			keyPath := filepath.Join(dir, "client-key.json")
			rawJSON, _ := json.Marshal(map[string]string{
				"keyId":    "key-123",
				"key":      tc.pem,
				"clientId": "client-abc",
			})
			if err := os.WriteFile(keyPath, rawJSON, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			cred, err := LoadClientKeyFile(keyPath)
			if err != nil {
				t.Fatalf("LoadClientKeyFile: %v", err)
			}
			now := time.Now().UTC()
			tokenStr, err := MintClientAssertion(cred, "", "https://idp.example.com", now)
			if err != nil {
				t.Fatalf("MintClientAssertion: %v", err)
			}

			parsed, err := jwt.ParseSigned(tokenStr, []jose.SignatureAlgorithm{jose.RS256})
			if err != nil {
				t.Fatalf("ParseSigned: %v", err)
			}
			if len(parsed.Headers) == 0 || parsed.Headers[0].KeyID != "key-123" {
				t.Fatalf("unexpected JWT headers: %+v", parsed.Headers)
			}

			var claims jwt.Claims
			if err := parsed.Claims(&rsaKey.PublicKey, &claims); err != nil {
				t.Fatalf("verifying assertion signature: %v", err)
			}
			if claims.Issuer != "client-abc" || claims.Subject != "client-abc" {
				t.Errorf("iss/sub = %q/%q, want client-abc", claims.Issuer, claims.Subject)
			}
			if len(claims.Audience) != 1 || claims.Audience[0] != "https://idp.example.com" {
				t.Errorf("aud = %v, want [https://idp.example.com]", claims.Audience)
			}
			if claims.ID == "" {
				t.Error("expected non-empty jti")
			}
		})
	}
}

func TestBFFFlow_PKCEAndPrivateKeyJWTAndSessionAuth(t *testing.T) {
	// Generate IdP signing key and client private_key_jwt key.
	idpKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey idp: %v", err)
	}
	clientKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey client: %v", err)
	}
	clientKeyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(clientKey),
	})
	keyFile := filepath.Join(t.TempDir(), "key.json")
	keyJSON, _ := json.Marshal(map[string]string{
		"keyId":    "client-kid-1",
		"key":      string(clientKeyPEM),
		"clientId": "candela-web",
	})
	if err := os.WriteFile(keyFile, keyJSON, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var capturedVerifier, capturedAssertionType, capturedAssertion string
	var idpMux = http.NewServeMux()
	idpSrv := httptest.NewServer(idpMux)
	defer idpSrv.Close()
	issuer := idpSrv.URL

	var issuedNonce string
	idpMux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                issuer,
			"authorization_endpoint":                issuer + "/authorize",
			"token_endpoint":                        issuer + "/token",
			"jwks_uri":                              issuer + "/jwks.json",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	idpMux.HandleFunc("/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		jwk := jose.JSONWebKey{Key: &idpKey.PublicKey, KeyID: "idp-1", Algorithm: string(jose.RS256), Use: "sig"}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	})
	idpMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		capturedVerifier = r.Form.Get("code_verifier")
		capturedAssertionType = r.Form.Get("client_assertion_type")
		capturedAssertion = r.Form.Get("client_assertion")

		// Verify client_assertion using clientKey.PublicKey!
		parsed, err := jwt.ParseSigned(capturedAssertion, []jose.SignatureAlgorithm{jose.RS256})
		if err != nil {
			http.Error(w, "bad assertion", http.StatusUnauthorized)
			return
		}
		var ac jwt.Claims
		if err := parsed.Claims(&clientKey.PublicKey, &ac); err != nil {
			http.Error(w, "bad assertion sig", http.StatusUnauthorized)
			return
		}

		signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: idpKey}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "idp-1"))
		idClaims := map[string]any{
			"iss":            issuer,
			"sub":            "sub-alice",
			"aud":            "candela-web",
			"exp":            time.Now().Add(time.Hour).Unix(),
			"iat":            time.Now().Unix(),
			"nonce":          issuedNonce,
			"email":          "Alice@Example.com",
			"email_verified": true,
			"name":           "Alice",
			"project_roles": map[string]any{
				"admin": map[string]any{"org1": "active"},
			},
		}
		idTok, _ := jwt.Signed(signer).Claims(idClaims).Serialize()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at-123",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     idTok,
		})
	})

	t.Setenv("OIDC_CLIENT_ID", "")
	sessStore := newMemSessionStore()
	userStore := newMemUserStore()

	bffCfg := BFFConfig{
		Enabled:        true,
		Issuer:         issuer,
		ClientKeyFile:  keyFile,
		RedirectURL:    "https://app.example.com/auth/callback",
		PostLogoutURL:  "/login",
		AllowedOrigins: []string{"https://app.example.com"},
		SessionTTL:     time.Hour,
	}
	provCfg := ProvisionConfig{
		AutoProvisionUsers:        true,
		DefaultUserDailyBudgetUSD: 15.0,
		AdminRoleClaim:            "project_roles",
		AdminRoleValue:            "admin",
	}

	bff, err := NewBFFHandler(context.Background(), bffCfg, provCfg, sessStore, userStore)
	if err != nil {
		t.Fatalf("NewBFFHandler: %v", err)
	}

	appMux := http.NewServeMux()
	bff.RegisterRoutes(appMux)
	appMux.HandleFunc("/protected", func(w http.ResponseWriter, r *http.Request) {
		id := FromContext(r.Context())
		if id == nil {
			http.Error(w, "no identity", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(id.Email))
	})

	protected := ChainAuthMiddlewareWithOptions(appMux, ChainMiddlewareOptions{
		UserStore:      userStore,
		SessionStore:   sessStore,
		CookieName:     bff.CookieName(),
		AllowedOrigins: bff.AllowedOrigins(),
		Provision:      provCfg,
		BFFEnabled:     true,
		UserAuth: func(ctx context.Context, email string) error {
			if _, err := userStore.GetUserByEmail(ctx, email); err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					return ErrNotRegistered
				}
				return err
			}
			return nil
		},
	})

	// 1. GET /auth/login
	loginReq := httptest.NewRequest(http.MethodGet, "/auth/login?return_to=/traces", nil)
	loginRec := httptest.NewRecorder()
	protected.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("/auth/login status = %d, want 302", loginRec.Code)
	}
	authLoc, err := url.Parse(loginRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parsing auth redirect: %v", err)
	}
	state := authLoc.Query().Get("state")
	issuedNonce = authLoc.Query().Get("nonce")
	codeChallenge := authLoc.Query().Get("code_challenge")
	if authLoc.Query().Get("code_challenge_method") != "S256" || codeChallenge == "" || state == "" || issuedNonce == "" {
		t.Fatalf("missing PKCE/state/nonce in auth redirect: %s", authLoc.String())
	}

	var txCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == bff.txCookieName {
			txCookie = c
		}
	}
	if txCookie == nil {
		t.Fatal("missing tx cookie from /auth/login")
	}

	// 2. GET /auth/callback
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/callback?code=auth-code-1&state="+url.QueryEscape(state), nil)
	cbReq.AddCookie(txCookie)
	cbRec := httptest.NewRecorder()
	protected.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound {
		t.Fatalf("/auth/callback status = %d, body=%s", cbRec.Code, cbRec.Body.String())
	}
	if cbRec.Header().Get("Location") != "/traces" {
		t.Errorf("callback redirect = %q, want /traces", cbRec.Header().Get("Location"))
	}
	if capturedAssertionType != jwtAssertionType || capturedAssertion == "" || capturedVerifier == "" {
		t.Errorf("expected private_key_jwt + PKCE verifier, got type=%q assertionLen=%d verifierLen=%d",
			capturedAssertionType, len(capturedAssertion), len(capturedVerifier))
	}
	if pkceS256(capturedVerifier) != codeChallenge {
		t.Errorf("PKCE code_challenge mismatch: sha256(verifier)=%q, redirect challenge=%q",
			pkceS256(capturedVerifier), codeChallenge)
	}
	var clearedTxCookie *http.Cookie
	for _, c := range cbRec.Result().Cookies() {
		if c.Name == bff.txCookieName {
			clearedTxCookie = c
		}
	}
	if clearedTxCookie == nil || clearedTxCookie.MaxAge >= 0 {
		t.Errorf("expected tx cookie to be cleared on callback, got %+v", clearedTxCookie)
	}

	// Verify auto-provisioned user & admin role & budget
	u, err := userStore.GetUserByEmail(context.Background(), "alice@example.com")
	if err != nil || u.Role != storage.RoleAdmin {
		t.Fatalf("expected auto-provisioned admin user, got (%+v, %v)", u, err)
	}
	if b := userStore.budgets["alice@example.com"]; b == nil || b.LimitUSD != 15.0 {
		t.Fatalf("expected $15.0 default budget, got %+v", b)
	}

	var sessCookie *http.Cookie
	for _, c := range cbRec.Result().Cookies() {
		if c.Name == defaultBFFCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || !sessCookie.Secure {
		t.Fatalf("missing or insecure session cookie: %+v", sessCookie)
	}

	// 3. GET /auth/me with session cookie
	meReq := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	meReq.AddCookie(sessCookie)
	meRec := httptest.NewRecorder()
	protected.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK || !strings.Contains(meRec.Body.String(), "alice@example.com") {
		t.Fatalf("/auth/me failed: code=%d body=%s", meRec.Code, meRec.Body.String())
	}

	// 4. GET /protected with session cookie -> succeeds
	protReq := httptest.NewRequest(http.MethodGet, "/protected", nil)
	protReq.AddCookie(sessCookie)
	protRec := httptest.NewRecorder()
	protected.ServeHTTP(protRec, protReq)
	if protRec.Code != http.StatusOK || protRec.Body.String() != "alice@example.com" {
		t.Fatalf("GET /protected failed: code=%d body=%s", protRec.Code, protRec.Body.String())
	}

	// 5. POST /protected with session cookie & NO Origin -> 403 CSRF!
	csrfFailReq := httptest.NewRequest(http.MethodPost, "/protected", nil)
	csrfFailReq.AddCookie(sessCookie)
	csrfFailRec := httptest.NewRecorder()
	protected.ServeHTTP(csrfFailRec, csrfFailReq)
	if csrfFailRec.Code != http.StatusForbidden {
		t.Fatalf("POST /protected without Origin = %d, want 403", csrfFailRec.Code)
	}

	// 6. POST /protected with allowed Origin -> 200 OK
	csrfOKReq := httptest.NewRequest(http.MethodPost, "/protected", nil)
	csrfOKReq.Header.Set("Origin", "https://app.example.com")
	csrfOKReq.AddCookie(sessCookie)
	csrfOKRec := httptest.NewRecorder()
	protected.ServeHTTP(csrfOKRec, csrfOKReq)
	if csrfOKRec.Code != http.StatusOK {
		t.Fatalf("POST /protected with allowed Origin = %d, want 200", csrfOKRec.Code)
	}

	// 7. POST /auth/logout -> deletes session
	logoutReq := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	logoutReq.Header.Set("Origin", "https://app.example.com")
	logoutReq.AddCookie(sessCookie)
	logoutRec := httptest.NewRecorder()
	protected.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("POST /auth/logout = %d, want 200", logoutRec.Code)
	}

	// Reusing logged-out cookie -> 401
	meAfter := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	meAfter.AddCookie(sessCookie)
	meAfterRec := httptest.NewRecorder()
	protected.ServeHTTP(meAfterRec, meAfter)
	if meAfterRec.Code != http.StatusUnauthorized {
		t.Fatalf("/auth/me after logout = %d, want 401", meAfterRec.Code)
	}
}

func TestChainAuthMiddleware_BearerHumanAutoProvision(t *testing.T) {
	idpKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                srv.URL,
			"jwks_uri":                              srv.URL + "/jwks.json",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		jwk := jose.JSONWebKey{Key: &idpKey.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig"}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	})

	chain, err := BuildResolverChain(context.Background(), []ResolverEntry{
		{Type: "oidc", Issuer: srv.URL, Audience: "cli-client"},
	}, BuildOptions{})
	if err != nil {
		t.Fatalf("BuildResolverChain: %v", err)
	}

	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: idpKey}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	tok, _ := jwt.Signed(signer).Claims(map[string]any{
		"iss":   srv.URL,
		"sub":   "bob-1",
		"aud":   "cli-client",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"iat":   time.Now().Unix(),
		"email": "bob@example.com",
		"roles": []string{"developer"},
	}).Serialize()

	userStore := newMemUserStore()
	handler := ChainAuthMiddlewareWithOptions(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), ChainMiddlewareOptions{
		Chain:     chain,
		UserStore: userStore,
		Provision: ProvisionConfig{
			AutoProvisionUsers:        true,
			DefaultUserDailyBudgetUSD: 5.0,
			AdminRoleClaim:            "roles",
			AdminRoleValue:            "admin",
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/candela.v1.TraceService/ListTraces", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	u, err := userStore.GetUserByEmail(context.Background(), "bob@example.com")
	if err != nil || u.Role != storage.RoleDeveloper {
		t.Fatalf("expected auto-provisioned developer user, got (%+v, %v)", u, err)
	}
	if b := userStore.budgets["bob@example.com"]; b == nil || b.LimitUSD != 5.0 {
		t.Fatalf("expected $5 budget, got %+v", b)
	}
	// Verify unused oidc import check is satisfied by referencing oidc.ScopeOpenID.
	_ = oidc.ScopeOpenID
}

type failingSessionStore struct {
	*memSessionStore
	getErr error
	delErr error
}

func (f *failingSessionStore) GetSession(ctx context.Context, idHash string) (*storage.Session, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.memSessionStore.GetSession(ctx, idHash)
}

func (f *failingSessionStore) DeleteSession(ctx context.Context, idHash string) error {
	if f.delErr != nil {
		return f.delErr
	}
	return f.memSessionStore.DeleteSession(ctx, idHash)
}

type failingBudgetUserStore struct {
	*memUserStore
	budgetErr error
}

func (f *failingBudgetUserStore) SetBudget(_ context.Context, _ *storage.BudgetRecord) error {
	return f.budgetErr
}

func TestBFF_EmailVerifiedAndErrorPaths(t *testing.T) {
	t.Setenv("OIDC_CLIENT_ID", "")
	idpKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	var emailVerifiedVal any
	var includeEmailVerified bool
	var issuedNonce string

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                srv.URL,
			"authorization_endpoint":                srv.URL + "/authorize",
			"token_endpoint":                        srv.URL + "/token",
			"jwks_uri":                              srv.URL + "/jwks.json",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		jwk := jose.JSONWebKey{Key: &idpKey.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig"}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: idpKey}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
		claims := map[string]any{
			"iss":   srv.URL,
			"sub":   "sub-1",
			"aud":   "client-1",
			"exp":   time.Now().Add(time.Hour).Unix(),
			"iat":   time.Now().Unix(),
			"nonce": issuedNonce,
			"email": "eve@example.com",
		}
		if includeEmailVerified {
			claims["email_verified"] = emailVerifiedVal
		}
		idTok, _ := jwt.Signed(signer).Claims(claims).Serialize()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     idTok,
		})
	})

	sessStore := &failingSessionStore{memSessionStore: newMemSessionStore()}
	userStore := newMemUserStore()

	bff, err := NewBFFHandler(context.Background(), BFFConfig{
		Enabled:        true,
		Issuer:         srv.URL,
		ClientID:       "client-1",
		ClientSecret:   "secret-1",
		RedirectURL:    "https://app.example.com/auth/callback",
		AllowedOrigins: []string{"https://app.example.com"},
		SessionTTL:     time.Hour,
	}, ProvisionConfig{AutoProvisionUsers: true}, sessStore, userStore)
	if err != nil {
		t.Fatalf("NewBFFHandler: %v", err)
	}
	if bff.tokenClient == nil || bff.tokenClient.Timeout == 0 {
		t.Fatalf("expected non-nil tokenClient with bounded timeout, got %+v", bff.tokenClient)
	}

	for _, tc := range []struct {
		name    string
		include bool
		val     any
	}{
		{"missing email_verified", false, nil},
		{"false email_verified", true, false},
		{"string email_verified", true, "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			includeEmailVerified = tc.include
			emailVerifiedVal = tc.val

			loginReq := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
			loginRec := httptest.NewRecorder()
			bff.HandleLogin(loginRec, loginReq)
			loc, _ := url.Parse(loginRec.Header().Get("Location"))
			state := loc.Query().Get("state")
			issuedNonce = loc.Query().Get("nonce")

			var txCookie *http.Cookie
			for _, c := range loginRec.Result().Cookies() {
				if c.Name == bff.txCookieName {
					txCookie = c
				}
			}

			cbReq := httptest.NewRequest(http.MethodGet, "/auth/callback?code=c1&state="+url.QueryEscape(state), nil)
			cbReq.AddCookie(txCookie)
			cbRec := httptest.NewRecorder()
			bff.HandleCallback(cbRec, cbReq)
			if cbRec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body=%s", cbRec.Code, cbRec.Body.String())
			}
			var cleared *http.Cookie
			for _, c := range cbRec.Result().Cookies() {
				if c.Name == bff.txCookieName {
					cleared = c
				}
			}
			if cleared == nil || cleared.MaxAge >= 0 {
				t.Fatalf("expected tx cookie cleared on 403 error, got %+v", cleared)
			}
		})
	}

	// Logout store error returns 500 and keeps session cookie intact.
	_ = sessStore.CreateSession(context.Background(), &storage.Session{
		IDHash:    HashSessionToken("tok-1"),
		UserID:    "alice@example.com",
		Email:     "alice@example.com",
		Role:      storage.RoleDeveloper,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	_ = userStore.CreateUser(context.Background(), &storage.UserRecord{
		ID:     "alice@example.com",
		Email:  "alice@example.com",
		Role:   storage.RoleAdmin,
		Status: storage.StatusActive,
	})

	sessStore.delErr = errors.New("db write error")
	logoutReq := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	logoutReq.Header.Set("Origin", "https://app.example.com")
	logoutReq.AddCookie(&http.Cookie{Name: bff.CookieName(), Value: "tok-1"})
	logoutRec := httptest.NewRecorder()
	bff.HandleLogout(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusInternalServerError {
		t.Fatalf("HandleLogout on store error = %d, want 500", logoutRec.Code)
	}
	if len(logoutRec.Result().Cookies()) != 0 {
		t.Fatalf("HandleLogout must not clear cookie on 500, got %+v", logoutRec.Result().Cookies())
	}
	sessStore.delErr = nil

	// HandleMe returns live updated role from userStore, 403 when inactive, 503 on store error.
	meReq := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	meReq.AddCookie(&http.Cookie{Name: bff.CookieName(), Value: "tok-1"})
	meRec := httptest.NewRecorder()
	bff.HandleMe(meRec, meReq)
	if meRec.Code != http.StatusOK || !strings.Contains(meRec.Body.String(), `"role":"admin"`) {
		t.Fatalf("HandleMe live role = (%d, %s), want 200 with role=admin", meRec.Code, meRec.Body.String())
	}

	userStore.users["alice@example.com"].Status = storage.StatusInactive
	meInactiveRec := httptest.NewRecorder()
	bff.HandleMe(meInactiveRec, meReq)
	if meInactiveRec.Code != http.StatusForbidden {
		t.Fatalf("HandleMe inactive = %d, want 403", meInactiveRec.Code)
	}

	sessStore.getErr = errors.New("postgres down")
	meErrRec := httptest.NewRecorder()
	bff.HandleMe(meErrRec, meReq)
	if meErrRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("HandleMe store error = %d, want 503", meErrRec.Code)
	}
}

func TestCheckOriginCSRF_WildcardRejected(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "https://app.example.com/auth/logout", nil)
	req.Host = "app.example.com"
	req.Header.Set("Origin", "https://evil.example.com")
	if err := CheckOriginCSRF(req, []string{"*"}); err == nil {
		t.Fatal("expected wildcard '*' to NOT allow cross-origin requests")
	}

	sameHostReq := httptest.NewRequest(http.MethodPost, "https://app.example.com/auth/logout", nil)
	sameHostReq.Host = "app.example.com"
	sameHostReq.Header.Set("X-Forwarded-Proto", "https")
	sameHostReq.Header.Set("Origin", "https://app.example.com")
	if err := CheckOriginCSRF(sameHostReq, []string{"*"}); err != nil {
		t.Fatalf("expected same-host origin to succeed when only wildcard was configured, got: %v", err)
	}
}

func TestEnsureProvisionedUser_RollsBackOnBudgetError(t *testing.T) {
	store := &failingBudgetUserStore{
		memUserStore: newMemUserStore(),
		budgetErr:    errors.New("budget write failed"),
	}
	_, err := EnsureProvisionedUser(context.Background(), store, &Identity{
		ID:    "sub-1",
		Email: "newuser@example.com",
	}, ProvisionConfig{
		AutoProvisionUsers:        true,
		DefaultUserDailyBudgetUSD: 10.0,
	})
	if err == nil {
		t.Fatal("expected error when SetBudget fails")
	}
	if _, lookupErr := store.GetUserByEmail(context.Background(), "newuser@example.com"); !errors.Is(lookupErr, storage.ErrNotFound) {
		t.Fatalf("expected user to be rolled back on SetBudget error, got lookupErr=%v", lookupErr)
	}
}

func TestChainAuthMiddleware_BFFDisabledAndLiveUserAndBearerMe(t *testing.T) {
	idpKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                srv.URL,
			"jwks_uri":                              srv.URL + "/jwks.json",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		jwk := jose.JSONWebKey{Key: &idpKey.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig"}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	})

	chain, err := BuildResolverChain(context.Background(), []ResolverEntry{
		{Type: "oidc", Issuer: srv.URL, Audience: "cli-client"},
	}, BuildOptions{})
	if err != nil {
		t.Fatalf("BuildResolverChain: %v", err)
	}

	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: idpKey}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	tok, _ := jwt.Signed(signer).Claims(map[string]any{
		"iss":   srv.URL,
		"sub":   "bob-1",
		"aud":   "cli-client",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"iat":   time.Now().Unix(),
		"email": "bob@example.com",
	}).Serialize()

	sessStore := &failingSessionStore{memSessionStore: newMemSessionStore()}
	_ = sessStore.CreateSession(context.Background(), &storage.Session{
		IDHash:    HashSessionToken("sess-1"),
		UserID:    "bob@example.com",
		Email:     "bob@example.com",
		Role:      storage.RoleDeveloper,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	userStore := newMemUserStore()
	_ = userStore.CreateUser(context.Background(), &storage.UserRecord{
		ID:     "bob@example.com",
		Email:  "bob@example.com",
		Role:   storage.RoleAdmin,
		Status: storage.StatusActive,
	})

	var sawRole any
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := FromContext(r.Context()); id != nil {
			sawRole = id.Claims["role"]
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(id.Email))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})

	// 1. BFF disabled rejects session cookie.
	hDisabled := ChainAuthMiddlewareWithOptions(inner, ChainMiddlewareOptions{
		Chain:        chain,
		UserStore:    userStore,
		SessionStore: sessStore,
		BFFEnabled:   false,
	})
	reqCookie := httptest.NewRequest(http.MethodGet, "/protected", nil)
	reqCookie.AddCookie(&http.Cookie{Name: defaultBFFCookieName, Value: "sess-1"})
	recDisabled := httptest.NewRecorder()
	hDisabled.ServeHTTP(recDisabled, reqCookie)
	if recDisabled.Code != http.StatusUnauthorized {
		t.Fatalf("disabled BFF with session cookie = %d, want 401", recDisabled.Code)
	}

	// 2. BFF enabled resolves live role, checks inactive, handles /auth/me with Bearer token.
	hEnabled := ChainAuthMiddlewareWithOptions(inner, ChainMiddlewareOptions{
		Chain:        chain,
		UserStore:    userStore,
		SessionStore: sessStore,
		BFFEnabled:   true,
	})
	recLive := httptest.NewRecorder()
	hEnabled.ServeHTTP(recLive, reqCookie)
	if recLive.Code != http.StatusOK || sawRole != storage.RoleAdmin {
		t.Fatalf("cookie auth live role = (%d, %v), want (200, admin)", recLive.Code, sawRole)
	}

	// /auth/me with Bearer attaches identity and live role.
	sawRole = nil
	meBearerReq := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	meBearerReq.Header.Set("Authorization", "Bearer "+tok)
	meBearerRec := httptest.NewRecorder()
	hEnabled.ServeHTTP(meBearerRec, meBearerReq)
	if meBearerRec.Code != http.StatusOK || sawRole != storage.RoleAdmin {
		t.Fatalf("/auth/me bearer = (%d, %v), want (200, admin)", meBearerRec.Code, sawRole)
	}

	// Inactive user rejected with 403 on cookie auth.
	userStore.users["bob@example.com"].Status = storage.StatusInactive
	recInactive := httptest.NewRecorder()
	hEnabled.ServeHTTP(recInactive, reqCookie)
	if recInactive.Code != http.StatusForbidden {
		t.Fatalf("inactive user cookie auth = %d, want 403", recInactive.Code)
	}

	// Transient session store error returns 503.
	sessStore.getErr = errors.New("timeout")
	rec503 := httptest.NewRecorder()
	hEnabled.ServeHTTP(rec503, reqCookie)
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("transient session store error = %d, want 503", rec503.Code)
	}
}

func TestChainAuthMiddleware_ConcurrentBearerMe(t *testing.T) {
	cache := NewIdentityCache(10, time.Minute)
	cachedClaims := map[string]any{"sub": "alice-sub", "role": "viewer"}
	cachedID := &Identity{
		ID:       "alice-sub",
		Email:    "alice@example.com",
		Provider: "oidc",
		Claims:   cachedClaims,
	}
	cache.Put("shared-bearer-token", cachedID)

	chain := NewResolverChain(cache)
	userStore := newMemUserStore()
	_ = userStore.CreateUser(context.Background(), &storage.UserRecord{
		ID:     "alice-sub",
		Email:  "alice@example.com",
		Role:   storage.RoleAdmin,
		Status: storage.StatusActive,
	})

	handler := ChainAuthMiddlewareWithOptions(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := FromContext(r.Context())
		if id == nil || id.Claims["role"] != storage.RoleAdmin {
			http.Error(w, "missing live admin role", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}), ChainMiddlewareOptions{
		Chain:     chain,
		UserStore: userStore,
	})

	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
			req.Header.Set("Authorization", "Bearer shared-bearer-token")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errs <- rec.Body.String()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatalf("concurrent /auth/me failed: %s", msg)
	}
	if cachedClaims["role"] != "viewer" {
		t.Fatalf("cached identity claims mutated: role=%v, want viewer", cachedClaims["role"])
	}
}

func TestSanitizeReturnTo(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"/traces", "/traces"},
		{"/traces?model=gpt-4o&q=100%25", "/traces?model=gpt-4o&q=100%25"},
		{"", "/"},
		{"https://evil.example", "/"},
		{"//evil.example", "/"},
		{`/\evil.example`, "/"},
		{"/%5Cevil.example", "/"},
		{"/%5cevil.example", "/"},
		{"/%2Fevil.example", "/"},
		{"/traces\r\nSet-Cookie: evil=1", "/"},
		{"/traces\tfoo", "/"},
		{"/traces\x00foo", "/"},
		{"/traces\x7ffoo", "/"},
		{"/traces%0d%0abar", "/"},
	}
	for _, tc := range tests {
		if got := sanitizeReturnTo(tc.raw); got != tc.want {
			t.Errorf("sanitizeReturnTo(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
