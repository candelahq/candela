package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"

	"github.com/candelahq/candela/pkg/storage"
)

const (
	defaultBFFCookieName = "__Host-candela_session"
	defaultBFFSessionTTL = 12 * time.Hour
	oidcTxCookieSuffix   = "_oidc_tx"
	oidcTxTTL            = 10 * time.Minute
	jwtAssertionType     = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
)

// BFFConfig configures server-side OIDC Backend-For-Frontend authentication.
type BFFConfig struct {
	Enabled         bool          `yaml:"enabled"`
	Issuer          string        `yaml:"issuer"`
	ClientID        string        `yaml:"client_id"`
	ClientSecretEnv string        `yaml:"client_secret_env"`
	ClientSecret    string        `yaml:"-"` // resolved from ClientSecretEnv / OIDC_CLIENT_SECRET
	ClientKeyFile   string        `yaml:"client_key_file"`
	RedirectURL     string        `yaml:"redirect_url"`
	PostLogoutURL   string        `yaml:"post_logout_url"`
	CookieName      string        `yaml:"cookie_name"`
	SessionTTL      time.Duration `yaml:"session_ttl"`
	AllowedOrigins  []string      `yaml:"allowed_origins"`
	Scopes          []string      `yaml:"scopes"`
}

// ApplyEnvOverrides populates empty BFF fields from standard OIDC_* env vars
// and resolves ClientSecret from ClientSecretEnv or OIDC_CLIENT_SECRET.
func (c *BFFConfig) ApplyEnvOverrides() {
	if c.Issuer == "" {
		c.Issuer = os.Getenv("OIDC_ISSUER")
	}
	if c.ClientID == "" {
		c.ClientID = os.Getenv("OIDC_CLIENT_ID")
	}
	if c.RedirectURL == "" {
		c.RedirectURL = os.Getenv("OIDC_REDIRECT_URL")
	}
	if c.PostLogoutURL == "" {
		c.PostLogoutURL = os.Getenv("OIDC_POST_LOGOUT_URL")
	}
	if c.ClientKeyFile == "" {
		c.ClientKeyFile = os.Getenv("OIDC_CLIENT_KEY_FILE")
	}
	if c.ClientSecret == "" && c.ClientSecretEnv != "" {
		c.ClientSecret = os.Getenv(c.ClientSecretEnv)
	}
	if c.ClientSecret == "" {
		c.ClientSecret = os.Getenv("OIDC_CLIENT_SECRET")
	}
	if c.CookieName == "" {
		c.CookieName = defaultBFFCookieName
	}
	if c.SessionTTL <= 0 {
		c.SessionTTL = defaultBFFSessionTTL
	}
	if len(c.Scopes) == 0 {
		c.Scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	}
}

// ProvisionConfig controls first-request auto-provisioning and role mapping
// for human OIDC users.
type ProvisionConfig struct {
	AutoProvisionUsers        bool    `yaml:"auto_provision_users"`
	DefaultUserDailyBudgetUSD float64 `yaml:"default_user_daily_budget_usd"`
	AdminRoleClaim            string  `yaml:"admin_role_claim"`
	AdminRoleValue            string  `yaml:"admin_role_value"`
}

// ClientKeyCredential represents an RFC 7523 RSA private key credential loaded
// from a standard JSON key file.
type ClientKeyCredential struct {
	KeyID      string
	ClientID   string
	PrivateKey *rsa.PrivateKey
}

type clientKeyFileJSON struct {
	KeyID    string `json:"keyId"`
	Key      string `json:"key"`
	ClientID string `json:"clientId"`
}

// LoadClientKeyFile parses a JSON private key file supporting PKCS#1 and PKCS#8 RSA PEM keys.
func LoadClientKeyFile(path string) (*ClientKeyCredential, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading client_key_file %q: %w", path, err)
	}
	return ParseClientKeyJSON(data)
}

// ParseClientKeyJSON parses JSON bytes containing keyId, PEM key, and optional clientId.
func ParseClientKeyJSON(data []byte) (*ClientKeyCredential, error) {
	var raw clientKeyFileJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing client key JSON: %w", err)
	}
	if strings.TrimSpace(raw.Key) == "" {
		return nil, fmt.Errorf("client key JSON missing 'key' field")
	}

	privKey, err := parseRSAPrivateKeyPEM([]byte(raw.Key))
	if err != nil {
		return nil, err
	}

	return &ClientKeyCredential{
		KeyID:      raw.KeyID,
		ClientID:   raw.ClientID,
		PrivateKey: privKey,
	}, nil
}

func parseRSAPrivateKeyPEM(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("failed to decode PEM block from client key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing RSA private key (PKCS#1 or PKCS#8): %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("client key is %T, expected *rsa.PrivateKey", parsed)
	}
	return rsaKey, nil
}

// MintClientAssertion signs a short-lived RFC 7523 RS256 client_assertion JWT.
func MintClientAssertion(cred *ClientKeyCredential, clientID, issuer string, now time.Time) (string, error) {
	if cred == nil || cred.PrivateKey == nil {
		return "", fmt.Errorf("client key credential is nil")
	}
	if clientID == "" {
		clientID = cred.ClientID
	}
	if clientID == "" {
		return "", fmt.Errorf("client_id is required for client_assertion")
	}
	if issuer == "" {
		return "", fmt.Errorf("issuer audience is required for client_assertion")
	}

	opts := (&jose.SignerOptions{}).WithType("JWT")
	if cred.KeyID != "" {
		opts = opts.WithHeader("kid", cred.KeyID)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: cred.PrivateKey}, opts)
	if err != nil {
		return "", fmt.Errorf("creating RS256 signer: %w", err)
	}

	jtiBytes := make([]byte, 16)
	if _, err := rand.Read(jtiBytes); err != nil {
		return "", fmt.Errorf("generating jti: %w", err)
	}

	cl := jwt.Claims{
		Issuer:   clientID,
		Subject:  clientID,
		Audience: jwt.Audience{issuer},
		IssuedAt: jwt.NewNumericDate(now),
		Expiry:   jwt.NewNumericDate(now.Add(1 * time.Minute)),
		ID:       hex.EncodeToString(jtiBytes),
	}
	signed, err := jwt.Signed(signer).Claims(cl).Serialize()
	if err != nil {
		return "", fmt.Errorf("signing client_assertion: %w", err)
	}
	return signed, nil
}

// privateKeyJWTRoundTripper injects RFC 7523 client_assertion parameters into
// OAuth2 token-exchange POST requests.
type privateKeyJWTRoundTripper struct {
	base     http.RoundTripper
	cred     *ClientKeyCredential
	clientID string
	issuer   string
	nowFn    func() time.Time
}

func (rt *privateKeyJWTRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}

	if req.Method != http.MethodPost || req.Body == nil {
		return base.RoundTrip(req)
	}
	ct := req.Header.Get("Content-Type")
	if ct != "" && !strings.Contains(strings.ToLower(ct), "application/x-www-form-urlencoded") {
		return base.RoundTrip(req)
	}

	bodyBytes, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("reading token request body: %w", err)
	}
	form, err := url.ParseQuery(string(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("parsing token request form: %w", err)
	}

	now := time.Now().UTC()
	if rt.nowFn != nil {
		now = rt.nowFn()
	}
	assertion, err := MintClientAssertion(rt.cred, rt.clientID, rt.issuer, now)
	if err != nil {
		return nil, err
	}

	form.Del("client_secret")
	if form.Get("client_id") == "" && rt.clientID != "" {
		form.Set("client_id", rt.clientID)
	}
	form.Set("client_assertion_type", jwtAssertionType)
	form.Set("client_assertion", assertion)

	encoded := form.Encode()
	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(strings.NewReader(encoded))
	cloned.ContentLength = int64(len(encoded))
	cloned.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(encoded)), nil
	}
	// Clear Basic auth header if oauth2 library added empty client_secret auth.
	cloned.Header.Del("Authorization")
	return base.RoundTrip(cloned)
}

// BFFHandler implements server-side OIDC login/callback/logout/me routes and
// manages opaque SHA-256 hashed sessions.
type BFFHandler struct {
	cfg          BFFConfig
	provCfg      ProvisionConfig
	provider     *oidc.Provider
	verifier     *oidc.IDTokenVerifier
	oauth2Cfg    oauth2.Config
	tokenClient  *http.Client
	sessions     storage.SessionStore
	users        storage.UserStore
	cliTokens    storage.CLITokenStore
	cliTokenTTL  time.Duration
	txSigningKey []byte
	txCookieName string
	allowedOrgs  map[string]bool
}

// NewBFFHandler initializes an OIDC BFF handler using OIDC discovery against cfg.Issuer.
func NewBFFHandler(
	ctx context.Context,
	cfg BFFConfig,
	provCfg ProvisionConfig,
	sessions storage.SessionStore,
	users storage.UserStore,
) (*BFFHandler, error) {
	cfg.ApplyEnvOverrides()
	if !cfg.Enabled {
		return nil, fmt.Errorf("bff: not enabled")
	}
	if cfg.Issuer == "" {
		return nil, fmt.Errorf("bff: issuer is required")
	}
	if cfg.RedirectURL == "" {
		return nil, fmt.Errorf("bff: redirect_url is required")
	}
	if sessions == nil {
		return nil, fmt.Errorf("bff: session store is required")
	}

	var cred *ClientKeyCredential
	if cfg.ClientKeyFile != "" {
		var err error
		cred, err = LoadClientKeyFile(cfg.ClientKeyFile)
		if err != nil {
			return nil, fmt.Errorf("bff: %w", err)
		}
		if cfg.ClientID == "" && cred.ClientID != "" {
			cfg.ClientID = cred.ClientID
		}
	}
	if cfg.ClientID == "" {
		return nil, fmt.Errorf("bff: client_id is required")
	}

	provider, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("bff: oidc discovery for %s: %w", cfg.Issuer, err)
	}

	return newBFFHandlerWithProvider(cfg, provCfg, provider, cred, sessions, users, nil)
}

func newBFFHandlerWithProvider(
	cfg BFFConfig,
	provCfg ProvisionConfig,
	provider *oidc.Provider,
	cred *ClientKeyCredential,
	sessions storage.SessionStore,
	users storage.UserStore,
	baseTransport http.RoundTripper,
) (*BFFHandler, error) {
	cfg.ApplyEnvOverrides()

	var tokenClient *http.Client
	if cred != nil {
		tokenClient = &http.Client{
			Timeout: 15 * time.Second,
			Transport: &privateKeyJWTRoundTripper{
				base:     baseTransport,
				cred:     cred,
				clientID: cfg.ClientID,
				issuer:   cfg.Issuer,
			},
		}
	} else {
		tokenClient = &http.Client{
			Timeout:   15 * time.Second,
			Transport: baseTransport,
		}
	}

	oauth2Cfg := oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		RedirectURL:  cfg.RedirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       cfg.Scopes,
	}
	if cred != nil {
		// Ensure oauth2 uses AuthStyleInParams so privateKeyJWTRoundTripper can
		// replace form params cleanly.
		oauth2Cfg.Endpoint.AuthStyle = oauth2.AuthStyleInParams
		oauth2Cfg.ClientSecret = ""
	}

	txKey := deriveTxSigningKey(cfg.ClientSecret, cred)
	txCookie := cfg.CookieName + oidcTxCookieSuffix
	if strings.HasPrefix(cfg.CookieName, "__Host-") {
		txCookie = "__Host-candela" + oidcTxCookieSuffix
	}

	allowedOrgs := make(map[string]bool, len(cfg.AllowedOrigins))
	for _, o := range cfg.AllowedOrigins {
		if normalized := normalizeOrigin(o); normalized != "" && normalized != "*" {
			allowedOrgs[normalized] = true
		}
	}

	return &BFFHandler{
		cfg:          cfg,
		provCfg:      provCfg,
		provider:     provider,
		verifier:     provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		oauth2Cfg:    oauth2Cfg,
		tokenClient:  tokenClient,
		sessions:     sessions,
		users:        users,
		txSigningKey: txKey,
		txCookieName: txCookie,
		allowedOrgs:  allowedOrgs,
	}, nil
}

func deriveTxSigningKey(secret string, cred *ClientKeyCredential) []byte {
	h := sha256.New()
	if secret != "" {
		h.Write([]byte("secret:"))
		h.Write([]byte(secret))
		return h.Sum(nil)
	}
	if cred != nil && cred.PrivateKey != nil {
		h.Write([]byte("rsa:"))
		h.Write(x509.MarshalPKCS1PrivateKey(cred.PrivateKey))
		return h.Sum(nil)
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

// RegisterRoutes mounts /auth/login, /auth/callback, /auth/logout, and /auth/me.
func (h *BFFHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/auth/login", h.HandleLogin)
	mux.HandleFunc("/auth/callback", h.HandleCallback)
	mux.HandleFunc("/auth/logout", h.HandleLogout)
	mux.HandleFunc("/auth/me", h.HandleMe)
}

// CookieName returns the configured session cookie name.
func (h *BFFHandler) CookieName() string {
	return h.cfg.CookieName
}

// AllowedOrigins returns the configured allowed origins slice.
func (h *BFFHandler) AllowedOrigins() []string {
	return h.cfg.AllowedOrigins
}

type oidcTxPayload struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	ReturnTo string `json:"r"`
	Exp      int64  `json:"e"`
}

// HandleLogin initiates the Authorization Code + PKCE OIDC flow.
func (h *BFFHandler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	state, err := randomBase64URL(32)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to initialize login")
		return
	}
	nonce, err := randomBase64URL(32)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to initialize login")
		return
	}
	verifier, err := randomBase64URL(32)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to initialize login")
		return
	}

	returnTo := sanitizeReturnTo(r.URL.Query().Get("return_to"))
	signedTx, err := h.encodeSignedTx(oidcTxPayload{
		State:    state,
		Nonce:    nonce,
		Verifier: verifier,
		ReturnTo: returnTo,
		Exp:      time.Now().UTC().Add(oidcTxTTL).Unix(),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to sign login state")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     h.txCookieName,
		Value:    signedTx,
		Path:     "/",
		MaxAge:   int(oidcTxTTL.Seconds()),
		HttpOnly: true,
		Secure:   h.cookieSecure(r, h.txCookieName),
		SameSite: http.SameSiteLaxMode,
	})

	challenge := pkceS256(verifier)
	authURL := h.oauth2Cfg.AuthCodeURL(
		state,
		oidc.Nonce(nonce),
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// HandleCallback validates state/nonce/PKCE, verifies the ID token, provisions
// the user if configured, persists an opaque session, and sets the session cookie.
func (h *BFFHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	fail := func(status int, msg string) {
		h.clearTxCookie(w, r)
		writeError(w, status, msg)
	}

	if oidcErr := r.URL.Query().Get("error"); oidcErr != "" {
		slog.Warn("bff callback: identity provider returned error", "error", oidcErr)
		fail(http.StatusUnauthorized, "authentication failed")
		return
	}

	txCookie, err := r.Cookie(h.txCookieName)
	if err != nil || txCookie.Value == "" {
		fail(http.StatusBadRequest, "missing login state cookie")
		return
	}
	txPayload, err := h.decodeSignedTx(txCookie.Value)
	if err != nil {
		slog.Warn("bff callback: invalid login state cookie", "error", err)
		fail(http.StatusBadRequest, "invalid or expired login state")
		return
	}

	gotState := r.URL.Query().Get("state")
	if !hmac.Equal([]byte(gotState), []byte(txPayload.State)) {
		fail(http.StatusBadRequest, "state mismatch")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		fail(http.StatusBadRequest, "missing authorization code")
		return
	}

	exCtx := r.Context()
	if h.tokenClient != nil {
		exCtx = context.WithValue(exCtx, oauth2.HTTPClient, h.tokenClient)
	}
	token, err := h.oauth2Cfg.Exchange(exCtx, code, oauth2.SetAuthURLParam("code_verifier", txPayload.Verifier))
	if err != nil {
		slog.Warn("bff callback: code exchange failed", "error", err)
		fail(http.StatusUnauthorized, "token exchange failed")
		return
	}

	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		fail(http.StatusUnauthorized, "missing id_token in token response")
		return
	}

	idToken, err := h.verifier.Verify(r.Context(), rawIDToken)
	if err != nil {
		slog.Warn("bff callback: id_token verification failed", "error", err)
		fail(http.StatusUnauthorized, "invalid id_token")
		return
	}
	if !hmac.Equal([]byte(idToken.Nonce), []byte(txPayload.Nonce)) {
		fail(http.StatusUnauthorized, "nonce mismatch")
		return
	}

	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		fail(http.StatusUnauthorized, "invalid id_token claims")
		return
	}

	if verified, ok := claims["email_verified"].(bool); !ok || !verified {
		fail(http.StatusForbidden, "email address is not verified")
		return
	}

	email := strings.ToLower(strings.TrimSpace(extractClaimString(claims, "email")))
	if email == "" {
		fail(http.StatusUnauthorized, "id_token missing email claim")
		return
	}

	identity := &Identity{
		ID:       idToken.Subject,
		Email:    email,
		Provider: "oidc:" + h.cfg.Issuer,
		Claims:   claims,
	}

	role := ExtractRoleFromClaims(claims, h.provCfg.AdminRoleClaim, h.provCfg.AdminRoleValue)
	userID := email
	if h.users != nil {
		rec, err := EnsureProvisionedUser(r.Context(), h.users, identity, h.provCfg)
		if err != nil {
			var forbiddenErr *ForbiddenError
			if errors.As(err, &forbiddenErr) || errors.Is(err, ErrNotRegistered) {
				fail(http.StatusForbidden, err.Error())
				return
			}
			slog.Error("bff callback: user lookup/provision failed", "email", email, "error", err)
			fail(http.StatusInternalServerError, "user provisioning failed")
			return
		}
		if rec != nil {
			userID = rec.ID
			if rec.Role != "" {
				role = rec.Role
			}
			_ = h.users.TouchLastSeen(r.Context(), rec.ID)
		}
	}

	rawSession, err := randomBase64URL(32)
	if err != nil {
		fail(http.StatusInternalServerError, "failed to create session")
		return
	}
	now := time.Now().UTC()
	sess := &storage.Session{
		IDHash:    HashSessionToken(rawSession),
		UserID:    userID,
		Email:     email,
		Role:      role,
		ExpiresAt: now.Add(h.cfg.SessionTTL),
		CreatedAt: now,
	}
	if err := h.sessions.CreateSession(r.Context(), sess); err != nil {
		slog.Error("bff callback: failed to persist session", "error", err)
		fail(http.StatusInternalServerError, "failed to create session")
		return
	}

	h.clearTxCookie(w, r)
	http.SetCookie(w, &http.Cookie{
		Name:     h.cfg.CookieName,
		Value:    rawSession,
		Path:     "/",
		MaxAge:   int(h.cfg.SessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   h.cookieSecure(r, h.cfg.CookieName),
		SameSite: http.SameSiteLaxMode,
	})

	http.Redirect(w, r, sanitizeReturnTo(txPayload.ReturnTo), http.StatusFound)
}

// HandleLogout terminates the BFF session after verifying Origin/Referer CSRF protection.
func (h *BFFHandler) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	if err := CheckOriginCSRF(r, h.cfg.AllowedOrigins); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}

	if c, err := r.Cookie(h.cfg.CookieName); err == nil && c.Value != "" {
		if delErr := h.sessions.DeleteSession(r.Context(), HashSessionToken(c.Value)); delErr != nil && !errors.Is(delErr, storage.ErrNotFound) {
			slog.Error("bff logout: failed to delete session", "error", delErr)
			writeError(w, http.StatusInternalServerError, "failed to terminate session")
			return
		}
	}

	h.clearCookie(w, r, h.cfg.CookieName)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"logged_out":      true,
		"post_logout_url": h.cfg.PostLogoutURL,
	})
}

// HandleMe returns the active BFF session identity, or 401 when unauthenticated.
func (h *BFFHandler) HandleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	if c, err := r.Cookie(h.cfg.CookieName); err == nil && c.Value != "" {
		sess, err := h.sessions.GetSession(r.Context(), HashSessionToken(c.Value))
		if err != nil {
			if !errors.Is(err, storage.ErrNotFound) {
				slog.Error("bff me: session lookup failed", "error", err)
				writeError(w, http.StatusServiceUnavailable, "session store unavailable")
				return
			}
		} else if sess != nil {
			role := sess.Role
			if h.users != nil {
				rec, uErr := lookupLiveUser(r.Context(), h.users, sess.UserID, sess.Email)
				if uErr != nil {
					if errors.Is(uErr, storage.ErrNotFound) {
						h.clearCookie(w, r, h.cfg.CookieName)
						w.WriteHeader(http.StatusUnauthorized)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"authenticated": false,
							"configured":    true,
						})
						return
					}
					slog.Error("bff me: user lookup failed", "user_id", sess.UserID, "error", uErr)
					writeError(w, http.StatusServiceUnavailable, "user store unavailable")
					return
				}
				if rec != nil {
					if rec.Status == storage.StatusInactive {
						writeError(w, http.StatusForbidden, "user account is inactive")
						return
					}
					if rec.Role != "" {
						role = rec.Role
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authenticated": true,
				"configured":    true,
				"user": map[string]any{
					"id":    sess.UserID,
					"email": sess.Email,
					"role":  role,
				},
			})
			return
		}
	}

	// Also support context identity (e.g., if authenticated via Bearer token).
	if id := FromContext(r.Context()); id != nil {
		role := storage.RoleDeveloper
		if rStr, ok := id.Claims["role"].(string); ok && rStr != "" {
			role = rStr
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authenticated": true,
			"configured":    true,
			"user": map[string]any{
				"id":    id.EffectiveID(),
				"email": id.Email,
				"role":  role,
			},
		})
		return
	}

	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"authenticated": false,
		"configured":    true,
	})
}

// NewDisabledAuthMeHandler serves /auth/me when BFF OIDC is disabled (e.g. local dev mode).
func NewDisabledAuthMeHandler(devMode bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		resp := map[string]any{
			"authenticated": devMode,
			"configured":    false,
			"dev_mode":      devMode,
		}
		if devMode {
			resp["user"] = map[string]any{
				"id":    "dev-admin",
				"email": "admin@localhost",
				"role":  storage.RoleAdmin,
			}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
}

func (h *BFFHandler) clearTxCookie(w http.ResponseWriter, r *http.Request) {
	h.clearCookie(w, r, h.txCookieName)
}

func (h *BFFHandler) clearCookie(w http.ResponseWriter, r *http.Request, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		Secure:   h.cookieSecure(r, name),
		SameSite: http.SameSiteLaxMode,
	})
}

func lookupLiveUser(ctx context.Context, users storage.UserStore, userID, email string) (*storage.UserRecord, error) {
	if email != "" {
		rec, err := users.GetUserByEmail(ctx, email)
		if err == nil || !errors.Is(err, storage.ErrNotFound) || userID == "" || strings.EqualFold(userID, email) {
			return rec, err
		}
	}
	if userID != "" {
		return users.GetUser(ctx, userID)
	}
	return nil, storage.ErrNotFound
}

func (h *BFFHandler) cookieSecure(r *http.Request, cookieName string) bool {
	if strings.HasPrefix(cookieName, "__Host-") {
		return true
	}
	if r != nil {
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			return true
		}
	}
	return strings.HasPrefix(strings.ToLower(h.cfg.RedirectURL), "https://")
}

func (h *BFFHandler) encodeSignedTx(p oidcTxPayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, h.txSigningKey)
	mac.Write([]byte(payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payloadB64 + "." + sigB64, nil
}

func (h *BFFHandler) decodeSignedTx(cookieVal string) (*oidcTxPayload, error) {
	parts := strings.SplitN(cookieVal, ".", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed tx cookie")
	}
	payloadB64, sigB64 := parts[0], parts[1]
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, fmt.Errorf("invalid tx signature encoding")
	}
	mac := hmac.New(sha256.New, h.txSigningKey)
	mac.Write([]byte(payloadB64))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return nil, fmt.Errorf("invalid tx signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, fmt.Errorf("invalid tx payload encoding")
	}
	var p oidcTxPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("invalid tx payload JSON: %w", err)
	}
	if time.Now().UTC().Unix() > p.Exp {
		return nil, fmt.Errorf("tx expired")
	}
	return &p, nil
}

// HashSessionToken computes the SHA-256 hex digest of an opaque session token.
func HashSessionToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomBase64URL(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func hasUnsafeRedirectChars(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == '\\' || b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func sanitizeReturnTo(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || hasUnsafeRedirectChars(raw) {
		return "/"
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil || !strings.HasPrefix(decoded, "/") || strings.HasPrefix(decoded, "//") || hasUnsafeRedirectChars(decoded) {
		return "/"
	}
	return raw
}

func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if raw == "*" {
		return "*"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

// CheckOriginCSRF verifies that an unsafe cookie-authenticated request originates
// from an allowed origin (or matches the request Host if allowedOrigins is empty).
func CheckOriginCSRF(r *http.Request, allowedOrigins []string) error {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return nil
	}

	reqOrigin := normalizeOrigin(r.Header.Get("Origin"))
	if reqOrigin == "" {
		reqOrigin = normalizeOrigin(r.Header.Get("Referer"))
	}
	if reqOrigin == "" {
		return fmt.Errorf("csrf check failed: missing Origin or Referer header")
	}

	var explicit []string
	for _, o := range allowedOrigins {
		if norm := normalizeOrigin(o); norm != "" && norm != "*" {
			explicit = append(explicit, norm)
		}
	}

	if len(explicit) == 0 {
		if r.Host == "" {
			return fmt.Errorf("csrf check failed: missing Host")
		}
		expectedScheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			expectedScheme = "https"
		}
		if reqOrigin == strings.ToLower(expectedScheme+"://"+r.Host) {
			return nil
		}
		return fmt.Errorf("csrf check failed: origin %q does not match host", reqOrigin)
	}

	for _, norm := range explicit {
		if norm == reqOrigin {
			return nil
		}
	}
	return fmt.Errorf("csrf check failed: origin %q not allowed", reqOrigin)
}

// ExtractRoleFromClaims inspects OIDC claims using adminRoleClaim and adminRoleValue
// and returns RoleAdmin if matched, else RoleDeveloper.
// Supports string values, string/any slices, dot-separated claim paths, and nested
// maps where either keys or values match adminRoleValue.
func ExtractRoleFromClaims(claims map[string]any, adminRoleClaim, adminRoleValue string) string {
	if len(claims) == 0 || adminRoleClaim == "" || adminRoleValue == "" {
		return storage.RoleDeveloper
	}

	val, ok := lookupClaim(claims, adminRoleClaim)
	if !ok {
		return storage.RoleDeveloper
	}
	if claimContainsValue(val, adminRoleValue) {
		return storage.RoleAdmin
	}
	return storage.RoleDeveloper
}

func lookupClaim(claims map[string]any, path string) (any, bool) {
	if v, ok := claims[path]; ok {
		return v, true
	}
	if !strings.Contains(path, ".") {
		return nil, false
	}
	var cur any = claims
	for _, seg := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func claimContainsValue(val any, target string) bool {
	switch v := val.(type) {
	case string:
		return v == target
	case []string:
		for _, item := range v {
			if item == target {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if claimContainsValue(item, target) {
				return true
			}
		}
	case map[string]any:
		for k, sub := range v {
			if k == target || claimContainsValue(sub, target) {
				return true
			}
		}
	}
	return false
}

// EnsureProvisionedUser looks up a human user in userStore by email and, when
// prov.AutoProvisionUsers is enabled, creates the user on first request with role
// mapped from claims and default daily budget assigned.
func EnsureProvisionedUser(
	ctx context.Context,
	userStore storage.UserStore,
	identity *Identity,
	prov ProvisionConfig,
) (*storage.UserRecord, error) {
	if userStore == nil || identity == nil || identity.Email == "" {
		return nil, nil
	}
	email := strings.ToLower(strings.TrimSpace(identity.Email))
	if strings.HasSuffix(email, ".gserviceaccount.com") {
		return nil, nil
	}

	user, err := userStore.GetUserByEmail(ctx, email)
	if err == nil && user != nil {
		if user.Status == storage.StatusInactive {
			return nil, &ForbiddenError{Message: "user account is inactive"}
		}
		return user, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}

	if !prov.AutoProvisionUsers {
		return nil, fmt.Errorf("%w: %s", ErrNotRegistered, email)
	}

	role := ExtractRoleFromClaims(identity.Claims, prov.AdminRoleClaim, prov.AdminRoleValue)
	var displayName *string
	if name := strings.TrimSpace(extractClaimString(identity.Claims, "name")); name != "" {
		displayName = &name
	}

	newUser := &storage.UserRecord{
		ID:          email,
		Email:       email,
		DisplayName: displayName,
		Role:        role,
		Status:      storage.StatusActive,
	}
	if createErr := userStore.CreateUser(ctx, newUser); createErr != nil {
		if errors.Is(createErr, storage.ErrAlreadyExists) || strings.Contains(createErr.Error(), "already exists") {
			existing, fetchErr := userStore.GetUserByEmail(ctx, email)
			if fetchErr == nil && existing != nil {
				if existing.Status == storage.StatusInactive {
					return nil, &ForbiddenError{Message: "user account is inactive"}
				}
				return existing, nil
			}
		}
		return nil, createErr
	}

	if prov.DefaultUserDailyBudgetUSD > 0 {
		if bErr := userStore.SetBudget(ctx, &storage.BudgetRecord{
			UserID:     newUser.ID,
			LimitUSD:   prov.DefaultUserDailyBudgetUSD,
			PeriodType: "daily",
		}); bErr != nil {
			slog.WarnContext(ctx, "auto-provision: failed to set default daily budget, rolling back user",
				"user_id", newUser.ID, "error", bErr)
			if delErr := userStore.DeleteUser(ctx, newUser.ID); delErr != nil {
				slog.WarnContext(ctx, "auto-provision: rollback DeleteUser failed",
					"user_id", newUser.ID, "error", delErr)
			}
			return nil, fmt.Errorf("auto-provision: setting default budget for %s: %w", newUser.ID, bErr)
		}
	}

	return newUser, nil
}
