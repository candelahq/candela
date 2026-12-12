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
	if authLoc.Query().Get("code_challenge_method") != "S256" || state == "" || issuedNonce == "" {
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
