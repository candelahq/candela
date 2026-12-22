package auth

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

const (
	// CLITokenPrefix identifies user-scoped revocable CLI bearer tokens minted
	// by Candela's BFF browser-to-CLI login flow or /api/v1/cli-tokens API.
	CLITokenPrefix = "cnd_cli_"

	defaultCLITokenTTL    = 30 * 24 * time.Hour
	maxCLITokenTTLDays    = 90
	cliAuthCodeTTL        = 2 * time.Minute
	cliTokenTouchInterval = 5 * time.Minute
	cliTokenMaxBodyBytes  = 8 * 1024
	cliTokenMaxNameLen    = 100
	cliTokenPrefixDisplay = 16
)

// SetCLITokenStore enables browser-to-CLI token issuance and self-service
// token management on the BFF handler.
func (h *BFFHandler) SetCLITokenStore(store storage.CLITokenStore, defaultTTL time.Duration) {
	h.cliTokens = store
	if defaultTTL <= 0 {
		defaultTTL = defaultCLITokenTTL
	}
	maxTTL := time.Duration(maxCLITokenTTLDays) * 24 * time.Hour
	if defaultTTL > maxTTL {
		defaultTTL = maxTTL
	}
	h.cliTokenTTL = defaultTTL
}

// RegisterCLITokenRoutes mounts the browser-to-CLI login/exchange endpoints
// and self-service CLI token management endpoints.
func (h *BFFHandler) RegisterCLITokenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/auth/cli-login", h.HandleCLILogin)
	mux.HandleFunc("/auth/cli-token", h.HandleCLITokenExchange)
	mux.HandleFunc("/api/v1/cli-tokens", h.HandleCLITokens)
	mux.HandleFunc("/api/v1/cli-tokens/", h.HandleCLITokenByID)
}

// ValidateLoopbackRedirectURI validates an RFC 8252 loopback callback URI for
// browser-to-CLI PKCE login. Only http://127.0.0.1:<port>/callback,
// http://localhost:<port>/callback, and http://[::1]:<port>/callback are accepted.
func ValidateLoopbackRedirectURI(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("redirect_uri is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid redirect_uri")
	}
	if u.Scheme != "http" {
		return "", fmt.Errorf("redirect_uri must use http scheme on loopback")
	}
	if u.User != nil {
		return "", fmt.Errorf("redirect_uri must not contain userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("redirect_uri must not contain query or fragment")
	}
	if u.Path != "/callback" {
		return "", fmt.Errorf("redirect_uri path must be /callback")
	}
	host := u.Hostname()
	switch host {
	case "127.0.0.1", "localhost", "::1":
	default:
		return "", fmt.Errorf("redirect_uri host must be loopback (127.0.0.1, localhost, or ::1)")
	}
	portStr := u.Port()
	if portStr == "" {
		return "", fmt.Errorf("redirect_uri must specify an explicit port")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("redirect_uri port must be between 1 and 65535")
	}
	return u.String(), nil
}

// GenerateCLIToken mints a high-entropy CLI bearer token along with its
// SHA-256 hex digest (for persistence) and non-secret display prefix.
func GenerateCLIToken() (raw, hash, prefix string, err error) {
	secret, err := randomBase64URL(32)
	if err != nil {
		return "", "", "", fmt.Errorf("generating cli token: %w", err)
	}
	raw = CLITokenPrefix + secret
	hash = HashSessionToken(raw)
	prefix = raw
	if len(prefix) > cliTokenPrefixDisplay {
		prefix = prefix[:cliTokenPrefixDisplay]
	}
	return raw, hash, prefix, nil
}

func sanitizeCLITokenName(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > cliTokenMaxNameLen {
		s = s[:cliTokenMaxNameLen]
	}
	if s == "" {
		return "cli"
	}
	return s
}

func validPKCEParam(s string) bool {
	return len(s) >= 43 && len(s) <= 128
}

// HandleCLILogin begins browser-to-CLI login. If the caller has no valid BFF
// session cookie, they are redirected to /auth/login?return_to=<this URL> so
// SSO completes first and returns here automatically.
func (h *BFFHandler) HandleCLILogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.cliTokens == nil {
		writeError(w, http.StatusServiceUnavailable, "cli token issuance not configured")
		return
	}

	q := r.URL.Query()
	redirectURI, err := ValidateLoopbackRedirectURI(q.Get("redirect_uri"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	state := q.Get("state")
	if strings.TrimSpace(state) == "" || len(state) > 512 {
		writeError(w, http.StatusBadRequest, "state is required")
		return
	}
	codeChallenge := q.Get("code_challenge")
	if !validPKCEParam(codeChallenge) {
		writeError(w, http.StatusBadRequest, "invalid code_challenge")
		return
	}
	if q.Get("code_challenge_method") != "S256" {
		writeError(w, http.StatusBadRequest, "code_challenge_method must be S256")
		return
	}
	name := sanitizeCLITokenName(q.Get("name"))

	redirectToLogin := func() {
		http.Redirect(w, r, "/auth/login?return_to="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
	}

	c, err := r.Cookie(h.cfg.CookieName)
	if err != nil || c.Value == "" {
		redirectToLogin()
		return
	}
	sess, err := h.sessions.GetSession(r.Context(), HashSessionToken(c.Value))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			redirectToLogin()
			return
		}
		slog.Error("bff cli-login: session lookup failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, "session store unavailable")
		return
	}
	if sess == nil {
		redirectToLogin()
		return
	}

	userID, email := sess.UserID, strings.ToLower(strings.TrimSpace(sess.Email))
	if h.users != nil {
		rec, uErr := lookupLiveUser(r.Context(), h.users, sess.UserID, sess.Email)
		if uErr != nil {
			if errors.Is(uErr, storage.ErrNotFound) {
				redirectToLogin()
				return
			}
			slog.Error("bff cli-login: user lookup failed", "user_id", sess.UserID, "error", uErr)
			writeError(w, http.StatusServiceUnavailable, "user store unavailable")
			return
		}
		if rec != nil {
			if rec.Status == storage.StatusInactive {
				writeError(w, http.StatusForbidden, "user account is inactive")
				return
			}
			userID = rec.ID
			email = strings.ToLower(strings.TrimSpace(rec.Email))
		}
	}

	rawCode, err := randomBase64URL(32)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create authorization code")
		return
	}
	now := time.Now().UTC()
	if err := h.cliTokens.CreateCLIAuthCode(r.Context(), &storage.CLIAuthCode{
		CodeHash:      HashSessionToken(rawCode),
		UserID:        userID,
		Email:         email,
		Name:          name,
		RedirectURI:   redirectURI,
		CodeChallenge: codeChallenge,
		ExpiresAt:     now.Add(cliAuthCodeTTL),
		CreatedAt:     now,
	}); err != nil {
		slog.Error("bff cli-login: failed to store authorization code", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to create authorization code")
		return
	}

	target := fmt.Sprintf("%s?code=%s&state=%s", redirectURI, url.QueryEscape(rawCode), url.QueryEscape(state))
	http.Redirect(w, r, target, http.StatusFound)
}

type cliTokenExchangeRequest struct {
	Code         string `json:"code"`
	CodeVerifier string `json:"code_verifier"`
	RedirectURI  string `json:"redirect_uri"`
	Name         string `json:"name"`
}

// HandleCLITokenExchange exchanges a single-use PKCE authorization code from
// GET /auth/cli-login for a revocable user-scoped CLI bearer token.
func (h *BFFHandler) HandleCLITokenExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.cliTokens == nil {
		writeError(w, http.StatusServiceUnavailable, "cli token issuance not configured")
		return
	}

	var req cliTokenExchangeRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, cliTokenMaxBodyBytes))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	if strings.TrimSpace(req.Code) == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}
	if !validPKCEParam(req.CodeVerifier) {
		writeError(w, http.StatusBadRequest, "invalid code_verifier")
		return
	}
	redirectURI, err := ValidateLoopbackRedirectURI(req.RedirectURI)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	rec, err := h.cliTokens.ConsumeCLIAuthCode(r.Context(), HashSessionToken(req.Code))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "invalid or expired authorization code")
			return
		}
		slog.Error("bff cli-token: failed to consume auth code", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to validate authorization code")
		return
	}

	if rec.RedirectURI != redirectURI {
		writeError(w, http.StatusUnauthorized, "redirect_uri mismatch")
		return
	}
	expectedChallenge := pkceS256(req.CodeVerifier)
	if !hmac.Equal([]byte(expectedChallenge), []byte(rec.CodeChallenge)) {
		writeError(w, http.StatusUnauthorized, "code_verifier mismatch")
		return
	}

	userID, email := rec.UserID, strings.ToLower(strings.TrimSpace(rec.Email))
	if h.users != nil {
		uRec, uErr := lookupLiveUser(r.Context(), h.users, rec.UserID, rec.Email)
		if uErr != nil {
			if errors.Is(uErr, storage.ErrNotFound) {
				writeError(w, http.StatusUnauthorized, "user not found")
				return
			}
			slog.Error("bff cli-token: user lookup failed", "user_id", rec.UserID, "error", uErr)
			writeError(w, http.StatusServiceUnavailable, "user store unavailable")
			return
		}
		if uRec != nil {
			if uRec.Status == storage.StatusInactive {
				writeError(w, http.StatusForbidden, "user account is inactive")
				return
			}
			userID = uRec.ID
			email = strings.ToLower(strings.TrimSpace(uRec.Email))
		}
	}

	name := rec.Name
	if strings.TrimSpace(req.Name) != "" {
		name = sanitizeCLITokenName(req.Name)
	}
	name = sanitizeCLITokenName(name)

	ttl := h.cliTokenTTL
	if ttl <= 0 {
		ttl = defaultCLITokenTTL
	}
	tok, raw, err := h.mintAndSaveCLIToken(r.Context(), userID, email, name, ttl)
	if err != nil {
		slog.Error("bff cli-token: failed to mint cli token", "user_id", userID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to create cli token")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token":        raw,
		"id":           tok.ID,
		"token_prefix": tok.TokenPrefix,
		"name":         tok.Name,
		"email":        tok.Email,
		"expires_at":   tok.ExpiresAt,
	})
}

func (h *BFFHandler) mintAndSaveCLIToken(
	ctx context.Context,
	userID, email, name string,
	ttl time.Duration,
) (*storage.CLIToken, string, error) {
	raw, hash, prefix, err := GenerateCLIToken()
	if err != nil {
		return nil, "", err
	}
	id, err := randomBase64URL(16)
	if err != nil {
		return nil, "", fmt.Errorf("generating cli token id: %w", err)
	}
	now := time.Now().UTC()
	tok := &storage.CLIToken{
		ID:          id,
		TokenHash:   hash,
		TokenPrefix: prefix,
		UserID:      userID,
		Email:       strings.ToLower(strings.TrimSpace(email)),
		Name:        sanitizeCLITokenName(name),
		CreatedAt:   now,
		ExpiresAt:   now.Add(ttl),
	}
	if err := h.cliTokens.CreateCLIToken(ctx, tok); err != nil {
		return nil, "", err
	}
	return tok, raw, nil
}

func (h *BFFHandler) callerIsAdmin(ctx context.Context, caller *User) bool {
	if caller == nil {
		return false
	}
	if role, ok := caller.Claims["role"].(string); ok && role == storage.RoleAdmin {
		return true
	}
	if h.users != nil {
		if rec, err := lookupLiveUser(ctx, h.users, caller.ID, caller.Email); err == nil && rec != nil {
			return rec.Role == storage.RoleAdmin
		}
	}
	return false
}

type createCLITokenRequest struct {
	Name    string `json:"name"`
	TTLDays int    `json:"ttl_days"`
}

// HandleCLITokens serves GET (list) and POST (create) on /api/v1/cli-tokens.
func (h *BFFHandler) HandleCLITokens(w http.ResponseWriter, r *http.Request) {
	if h.cliTokens == nil {
		writeError(w, http.StatusServiceUnavailable, "cli token management not configured")
		return
	}
	caller := FromContext(r.Context())
	if caller == nil {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	callerID := caller.EffectiveID()

	switch r.Method {
	case http.MethodGet:
		targetUserID := callerID
		if qUser := strings.TrimSpace(r.URL.Query().Get("user_id")); qUser != "" && qUser != callerID {
			if !h.callerIsAdmin(r.Context(), caller) {
				writeError(w, http.StatusForbidden, "admin access required to list another user's tokens")
				return
			}
			targetUserID = qUser
		}
		tokens, err := h.cliTokens.ListCLITokens(r.Context(), targetUserID)
		if err != nil {
			slog.Error("cli-tokens list failed", "user_id", targetUserID, "error", err)
			writeError(w, http.StatusInternalServerError, "failed to list cli tokens")
			return
		}
		if tokens == nil {
			tokens = []*storage.CLIToken{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"tokens": tokens})

	case http.MethodPost:
		var req createCLITokenRequest
		if r.Body != nil {
			dec := json.NewDecoder(io.LimitReader(r.Body, cliTokenMaxBodyBytes))
			if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				writeError(w, http.StatusBadRequest, "invalid JSON request body")
				return
			}
		}
		ttl := h.cliTokenTTL
		if ttl <= 0 {
			ttl = defaultCLITokenTTL
		}
		if req.TTLDays > 0 {
			days := req.TTLDays
			if days > maxCLITokenTTLDays {
				days = maxCLITokenTTLDays
			}
			ttl = time.Duration(days) * 24 * time.Hour
		}
		tok, raw, err := h.mintAndSaveCLIToken(r.Context(), callerID, caller.Email, req.Name, ttl)
		if err != nil {
			slog.Error("cli-tokens create failed", "user_id", callerID, "error", err)
			writeError(w, http.StatusInternalServerError, "failed to create cli token")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":        raw,
			"id":           tok.ID,
			"token_prefix": tok.TokenPrefix,
			"name":         tok.Name,
			"email":        tok.Email,
			"created_at":   tok.CreatedAt,
			"expires_at":   tok.ExpiresAt,
		})

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// HandleCLITokenByID serves DELETE /api/v1/cli-tokens/{id}.
func (h *BFFHandler) HandleCLITokenByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.cliTokens == nil {
		writeError(w, http.StatusServiceUnavailable, "cli token management not configured")
		return
	}
	caller := FromContext(r.Context())
	if caller == nil {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}

	id := strings.TrimPrefix(r.URL.Path, "/api/v1/cli-tokens/")
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusBadRequest, "invalid token id")
		return
	}

	tok, err := h.cliTokens.GetCLITokenByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "cli token not found")
			return
		}
		slog.Error("cli-tokens lookup failed", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to look up cli token")
		return
	}

	if tok.UserID != caller.EffectiveID() && !h.callerIsAdmin(r.Context(), caller) {
		writeError(w, http.StatusForbidden, "cannot revoke another user's token")
		return
	}

	if err := h.cliTokens.DeleteCLIToken(r.Context(), id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "cli token not found")
			return
		}
		slog.Error("cli-tokens delete failed", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to revoke cli token")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"revoked": true,
		"id":      id,
	})
}

// resolveCLIToken validates a cnd_cli_* bearer token directly against
// CLITokenStore and UserStore (never cached so revocation is immediate).
func resolveCLIToken(
	ctx context.Context,
	rawToken string,
	store storage.CLITokenStore,
	users storage.UserStore,
) (*User, error) {
	if store == nil {
		return nil, errors.New("cli token authentication not configured")
	}
	tokHash := HashSessionToken(rawToken)
	tok, err := store.GetCLIToken(ctx, tokHash)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, errors.New("invalid or expired cli token")
		}
		return nil, fmt.Errorf("cli token lookup failed: %w", err)
	}

	role := storage.RoleDeveloper
	email := strings.ToLower(strings.TrimSpace(tok.Email))
	userID := tok.UserID
	if users != nil {
		rec, uErr := lookupLiveUser(ctx, users, tok.UserID, tok.Email)
		if uErr != nil {
			if errors.Is(uErr, storage.ErrNotFound) {
				return nil, errors.New("cli token user not found")
			}
			return nil, fmt.Errorf("cli token user lookup failed: %w", uErr)
		}
		if rec != nil {
			if rec.Status == storage.StatusInactive {
				return nil, &ForbiddenError{Message: "user account is inactive"}
			}
			userID = rec.ID
			email = strings.ToLower(strings.TrimSpace(rec.Email))
			if rec.Role != "" {
				role = rec.Role
			}
		}
	}

	now := time.Now().UTC()
	if tok.LastUsedAt == nil || now.Sub(*tok.LastUsedAt) >= cliTokenTouchInterval {
		touchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		go func() {
			defer cancel()
			if tErr := store.TouchCLITokenLastUsed(touchCtx, tokHash, now); tErr != nil {
				slog.Debug("cli token last_used_at update failed", "error", tErr)
			}
		}()
	}

	return &User{
		ID:       userID,
		Email:    email,
		Provider: "cli-token",
		Claims: map[string]any{
			"role":     role,
			"token_id": tok.ID,
		},
	}, nil
}
