package cloudauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

const (
	// OIDCTokenTypeAuto selects access_token when it is a JWT containing a
	// non-empty email claim, and otherwise falls back to id_token.
	OIDCTokenTypeAuto        = "auto"
	OIDCTokenTypeIDToken     = "id_token"
	OIDCTokenTypeAccessToken = "access_token"

	oidcRefreshSkew = 60 * time.Second
	oidcMaxBodySize = 1 << 20 // 1 MiB
)

// DefaultOIDCScopes returns the default scopes requested during CLI OIDC login.
func DefaultOIDCScopes() []string {
	return []string{"openid", "email", "profile", "offline_access"}
}

// OIDCConfig configures generic RFC 8252 Authorization Code + PKCE login for
// any OIDC-compliant identity provider (Zitadel, Okta, Auth0, Keycloak, etc.).
type OIDCConfig struct {
	Issuer       string   `yaml:"issuer"`
	ClientID     string   `yaml:"client_id"`
	Scopes       []string `yaml:"scopes,omitempty"`
	TokenType    string   `yaml:"token_type,omitempty"`
	RedirectPort int      `yaml:"redirect_port,omitempty"`
}

func (c OIDCConfig) normalizedIssuer() string {
	return strings.TrimRight(strings.TrimSpace(c.Issuer), "/")
}

func (c OIDCConfig) normalizedClientID() string {
	return strings.TrimSpace(c.ClientID)
}

func (c OIDCConfig) normalizedScopes() []string {
	if len(c.Scopes) == 0 {
		return DefaultOIDCScopes()
	}
	return c.Scopes
}

func (c OIDCConfig) normalizedTokenType() string {
	switch strings.ToLower(strings.TrimSpace(c.TokenType)) {
	case "", OIDCTokenTypeAuto:
		return OIDCTokenTypeAuto
	case OIDCTokenTypeIDToken:
		return OIDCTokenTypeIDToken
	case OIDCTokenTypeAccessToken:
		return OIDCTokenTypeAccessToken
	default:
		return OIDCTokenTypeAuto
	}
}

// OIDCDiscovery holds the endpoints loaded from .well-known/openid-configuration.
type OIDCDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
}

// OIDCTokenEntry holds cached tokens for a single (issuer, client_id) pair.
type OIDCTokenEntry struct {
	Issuer           string    `json:"issuer"`
	ClientID         string    `json:"client_id"`
	AccessToken      string    `json:"access_token,omitempty"`
	IDToken          string    `json:"id_token,omitempty"`
	RefreshToken     string    `json:"refresh_token,omitempty"`
	TokenType        string    `json:"token_type,omitempty"`
	Email            string    `json:"email,omitempty"`
	ExpiresAt        time.Time `json:"expires_at,omitempty"`
	IDTokenExpiresAt time.Time `json:"id_token_expires_at,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// OIDCTokenStorePath returns the path to Candela's cached OIDC tokens file.
func OIDCTokenStorePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolving home directory: %w", err)
	}
	return filepath.Join(home, ".config", "candela", "oidc-tokens.json"), nil
}

func oidcEntryKey(cfg OIDCConfig) string {
	return cfg.normalizedIssuer() + "|" + cfg.normalizedClientID()
}

func loadOIDCTokenMap(path string) (map[string]*OIDCTokenEntry, error) {
	// #nosec G304 -- path is ~/.config/candela/oidc-tokens.json or test override
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]*OIDCTokenEntry{}, nil
		}
		return nil, fmt.Errorf("reading OIDC token store: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]*OIDCTokenEntry{}, nil
	}
	var m map[string]*OIDCTokenEntry
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing OIDC token store: %w", err)
	}
	if m == nil {
		m = map[string]*OIDCTokenEntry{}
	}
	return m, nil
}

func saveOIDCTokenMap(path string, m map[string]*OIDCTokenEntry) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating OIDC token dir: %w", err)
	}
	// #nosec G117 -- intentional persistent OIDC token cache stored with mode 0600
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding OIDC token store: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".oidc-tokens-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp token file: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp token file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("writing temp token file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("closing temp token file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replacing OIDC token store: %w", err)
	}
	return nil
}

func isAllowedEndpointURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Scheme, "https") {
		return true
	}
	if strings.EqualFold(u.Scheme, "http") {
		h := u.Hostname()
		return h == "127.0.0.1" || h == "localhost" || h == "::1"
	}
	return false
}

// DiscoverOIDC fetches and validates authorization_endpoint and token_endpoint
// from <issuer>/.well-known/openid-configuration.
func DiscoverOIDC(ctx context.Context, client *http.Client, issuer string) (*OIDCDiscovery, error) {
	issuer = strings.TrimRight(strings.TrimSpace(issuer), "/")
	if issuer == "" {
		return nil, fmt.Errorf("OIDC issuer is required")
	}
	if !isAllowedEndpointURL(issuer) {
		return nil, fmt.Errorf("OIDC issuer must use https (or http on loopback): %q", issuer)
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}

	discURL := issuer + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discURL, nil)
	if err != nil {
		return nil, fmt.Errorf("building OIDC discovery request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching OIDC discovery %s: %w", discURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OIDC discovery %s returned HTTP %d", discURL, resp.StatusCode)
	}
	var doc OIDCDiscovery
	if err := json.NewDecoder(io.LimitReader(resp.Body, oidcMaxBodySize)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decoding OIDC discovery response: %w", err)
	}
	if !isAllowedEndpointURL(doc.AuthorizationEndpoint) {
		return nil, fmt.Errorf("OIDC discovery returned invalid authorization_endpoint: %q", doc.AuthorizationEndpoint)
	}
	if !isAllowedEndpointURL(doc.TokenEndpoint) {
		return nil, fmt.Errorf("OIDC discovery returned invalid token_endpoint: %q", doc.TokenEndpoint)
	}
	return &doc, nil
}

// OIDCLoginOptions configures dependencies for OIDCLoginWithOptions (tests).
type OIDCLoginOptions struct {
	HTTPClient  *http.Client
	OpenBrowser func(url string) error
	StorePath   string
	Output      io.Writer
}

// OIDCLogin performs an RFC 8252 Authorization Code + PKCE browser login and
// stores the resulting tokens in ~/.config/candela/oidc-tokens.json.
func OIDCLogin(ctx context.Context, cfg OIDCConfig) (*OIDCTokenEntry, error) {
	return OIDCLoginWithOptions(ctx, cfg, OIDCLoginOptions{})
}

// OIDCLoginWithOptions performs an OIDC PKCE login with injectable dependencies.
func OIDCLoginWithOptions(ctx context.Context, cfg OIDCConfig, opts OIDCLoginOptions) (*OIDCTokenEntry, error) {
	issuer := cfg.normalizedIssuer()
	clientID := cfg.normalizedClientID()
	if issuer == "" || clientID == "" {
		return nil, fmt.Errorf("oidc issuer and client_id are required")
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	storePath := opts.StorePath
	if storePath == "" {
		var err error
		storePath, err = OIDCTokenStorePath()
		if err != nil {
			return nil, err
		}
	}
	openBrowserFn := opts.OpenBrowser
	if openBrowserFn == nil {
		openBrowserFn = openBrowser
	}
	out := opts.Output
	if out == nil {
		out = os.Stdout
	}

	disc, err := DiscoverOIDC(ctx, httpClient, issuer)
	if err != nil {
		return nil, err
	}

	state, err := randomOIDCToken(32)
	if err != nil {
		return nil, fmt.Errorf("generating state: %w", err)
	}
	verifier, err := randomOIDCToken(32)
	if err != nil {
		return nil, fmt.Errorf("generating PKCE verifier: %w", err)
	}
	challenge := oidcPKCEChallenge(verifier)

	listenAddr := fmt.Sprintf("127.0.0.1:%d", cfg.RedirectPort)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("starting loopback callback server on %s: %w", listenAddr, err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errStr := q.Get("error"); errStr != "" {
			desc := q.Get("error_description")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<html><body><h2>Authentication failed</h2><p>%s</p></body></html>", html.EscapeString(errStr))
			select {
			case errCh <- fmt.Errorf("OIDC provider returned error %q: %s", errStr, desc):
			default:
			}
			return
		}
		if !hmac.Equal([]byte(q.Get("state")), []byte(state)) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintln(w, "Invalid state parameter")
			select {
			case errCh <- errors.New("OIDC callback state mismatch"):
			default:
			}
			return
		}
		code := q.Get("code")
		if code == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintln(w, "Missing authorization code")
			select {
			case errCh <- errors.New("OIDC callback missing authorization code"):
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintln(w, "<html><body><h2>Candela login successful</h2><p>You can close this tab and return to your terminal.</p></body></html>")
		select {
		case codeCh <- code:
		default:
		}
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			select {
			case errCh <- serveErr:
			default:
			}
		}
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	params := url.Values{}
	params.Set("response_type", "code")
	params.Set("client_id", clientID)
	params.Set("redirect_uri", redirectURI)
	params.Set("scope", strings.Join(cfg.normalizedScopes(), " "))
	params.Set("state", state)
	params.Set("code_challenge", challenge)
	params.Set("code_challenge_method", "S256")
	sep := "?"
	if strings.Contains(disc.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	authURL := disc.AuthorizationEndpoint + sep + params.Encode()

	if err := openBrowserFn(authURL); err != nil {
		_, _ = fmt.Fprintf(out, "Open this URL in your browser to sign in:\n  %s\n", authURL)
	} else {
		_, _ = fmt.Fprintf(out, "Opening browser for OIDC login...\nIf it does not open, visit:\n  %s\n", authURL)
	}

	var code string
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case cbErr := <-errCh:
		return nil, cbErr
	case code = <-codeCh:
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", verifier)

	entry, err := exchangeOIDCToken(ctx, httpClient, disc.TokenEndpoint, form, cfg, "")
	if err != nil {
		return nil, err
	}

	m, err := loadOIDCTokenMap(storePath)
	if err != nil {
		return nil, err
	}
	m[oidcEntryKey(cfg)] = entry
	if err := saveOIDCTokenMap(storePath, m); err != nil {
		return nil, err
	}
	return entry, nil
}

type oidcTokenResponse struct {
	AccessToken  string `json:"access_token"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

func exchangeOIDCToken(
	ctx context.Context,
	client *http.Client,
	tokenEndpoint string,
	form url.Values,
	cfg OIDCConfig,
	fallbackRefresh string,
) (*OIDCTokenEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("building OIDC token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("OIDC token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxBodySize))
	if err != nil {
		return nil, fmt.Errorf("reading OIDC token response: %w", err)
	}
	var tr oidcTokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("decoding OIDC token response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || tr.Error != "" {
		return nil, fmt.Errorf("OIDC token exchange failed (HTTP %d): %s %s", resp.StatusCode, tr.Error, tr.ErrorDesc)
	}

	now := time.Now().UTC()
	entry := &OIDCTokenEntry{
		Issuer:       cfg.normalizedIssuer(),
		ClientID:     cfg.normalizedClientID(),
		AccessToken:  tr.AccessToken,
		IDToken:      tr.IDToken,
		RefreshToken: tr.RefreshToken,
		TokenType:    tr.TokenType,
		UpdatedAt:    now,
	}
	if entry.RefreshToken == "" {
		entry.RefreshToken = fallbackRefresh
	}
	if tr.ExpiresIn > 0 {
		entry.ExpiresAt = now.Add(time.Duration(tr.ExpiresIn) * time.Second)
	} else if exp, ok := jwtExpiry(tr.AccessToken); ok {
		entry.ExpiresAt = exp
	}
	if exp, ok := jwtExpiry(tr.IDToken); ok {
		entry.IDTokenExpiresAt = exp
	}
	if email := jwtClaimString(tr.IDToken, "email"); email != "" {
		entry.Email = email
	} else if email := jwtClaimString(tr.AccessToken, "email"); email != "" {
		entry.Email = email
	}
	return entry, nil
}

// OIDCTokenSource implements oauth2.TokenSource using cached OIDC tokens with
// automatic refresh_token renewal and token_type auto-selection.
type OIDCTokenSource struct {
	cfg        OIDCConfig
	httpClient *http.Client
	storePath  string
	mu         sync.Mutex
}

// NewOIDCTokenSource creates a reusable OIDC TokenSource backed by
// ~/.config/candela/oidc-tokens.json.
func NewOIDCTokenSource(cfg OIDCConfig) *OIDCTokenSource {
	return &OIDCTokenSource{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
}

// NewOIDCTokenSourceWithOptions creates an OIDCTokenSource with custom client/path (for tests).
func NewOIDCTokenSourceWithOptions(cfg OIDCConfig, httpClient *http.Client, storePath string) *OIDCTokenSource {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &OIDCTokenSource{
		cfg:        cfg,
		httpClient: httpClient,
		storePath:  storePath,
	}
}

func (s *OIDCTokenSource) resolvePath() (string, error) {
	if s.storePath != "" {
		return s.storePath, nil
	}
	return OIDCTokenStorePath()
}

// Token returns a valid bearer token (id_token or access_token per config),
// refreshing automatically via refresh_token when within the expiry skew window.
func (s *OIDCTokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	path, err := s.resolvePath()
	if err != nil {
		return nil, err
	}
	m, err := loadOIDCTokenMap(path)
	if err != nil {
		return nil, err
	}
	entry := m[oidcEntryKey(s.cfg)]
	if entry == nil {
		return nil, errors.New("no OIDC session found — run: candela auth login --provider oidc")
	}

	tok, exp := selectOIDCBearerToken(entry, s.cfg.normalizedTokenType())
	if tok != "" && (exp.IsZero() || time.Now().UTC().Add(oidcRefreshSkew).Before(exp)) {
		return &oauth2.Token{
			AccessToken: tok,
			TokenType:   "Bearer",
			Expiry:      exp,
		}, nil
	}

	if entry.RefreshToken == "" {
		return nil, errors.New("OIDC session expired — run: candela auth login --provider oidc")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	disc, err := DiscoverOIDC(ctx, s.httpClient, s.cfg.normalizedIssuer())
	if err != nil {
		return nil, fmt.Errorf("OIDC refresh discovery failed (%w) — run: candela auth login --provider oidc", err)
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", s.cfg.normalizedClientID())
	form.Set("refresh_token", entry.RefreshToken)
	refreshed, err := exchangeOIDCToken(ctx, s.httpClient, disc.TokenEndpoint, form, s.cfg, entry.RefreshToken)
	if err != nil {
		return nil, fmt.Errorf("OIDC session expired (%w) — run: candela auth login --provider oidc", err)
	}
	if refreshed.Email == "" {
		refreshed.Email = entry.Email
	}
	if refreshed.IDToken == "" {
		refreshed.IDToken = entry.IDToken
		refreshed.IDTokenExpiresAt = entry.IDTokenExpiresAt
	}
	m[oidcEntryKey(s.cfg)] = refreshed
	if err := saveOIDCTokenMap(path, m); err != nil {
		return nil, err
	}

	newTok, newExp := selectOIDCBearerToken(refreshed, s.cfg.normalizedTokenType())
	if newTok == "" {
		return nil, errors.New("OIDC refresh returned no usable token — run: candela auth login --provider oidc")
	}
	return &oauth2.Token{
		AccessToken: newTok,
		TokenType:   "Bearer",
		Expiry:      newExp,
	}, nil
}

// selectOIDCBearerToken picks either access_token or id_token according to mode.
func selectOIDCBearerToken(entry *OIDCTokenEntry, mode string) (string, time.Time) {
	if entry == nil {
		return "", time.Time{}
	}
	switch mode {
	case OIDCTokenTypeAccessToken:
		return entry.AccessToken, entry.ExpiresAt
	case OIDCTokenTypeIDToken:
		return entry.IDToken, entry.IDTokenExpiresAt
	default: // OIDCTokenTypeAuto
		if entry.AccessToken != "" && jwtClaimString(entry.AccessToken, "email") != "" {
			return entry.AccessToken, entry.ExpiresAt
		}
		if entry.IDToken != "" {
			return entry.IDToken, entry.IDTokenExpiresAt
		}
		return entry.AccessToken, entry.ExpiresAt
	}
}

// OIDCStatus returns cached credential metadata for cfg without triggering refresh.
func OIDCStatus(cfg OIDCConfig) (*CredentialStatus, error) {
	return OIDCStatusWithPath(cfg, "")
}

// OIDCStatusWithPath returns cached credential metadata from an explicit path.
func OIDCStatusWithPath(cfg OIDCConfig, storePath string) (*CredentialStatus, error) {
	if storePath == "" {
		var err error
		storePath, err = OIDCTokenStorePath()
		if err != nil {
			return nil, err
		}
	}
	m, err := loadOIDCTokenMap(storePath)
	if err != nil {
		return nil, err
	}
	entry := m[oidcEntryKey(cfg)]
	if entry == nil {
		return &CredentialStatus{Provider: "oidc", Valid: false, FilePath: storePath}, nil
	}
	_, exp := selectOIDCBearerToken(entry, cfg.normalizedTokenType())
	var expiresIn time.Duration
	if !exp.IsZero() {
		expiresIn = time.Until(exp)
	}
	valid := entry.RefreshToken != "" || exp.IsZero() || expiresIn > 0
	return &CredentialStatus{
		Provider:  "oidc",
		Account:   entry.Email,
		ExpiresIn: expiresIn,
		Valid:     valid,
		FilePath:  storePath,
	}, nil
}

// OIDCLogout removes the cached OIDC token entry for cfg.
func OIDCLogout(cfg OIDCConfig) error {
	return OIDCLogoutWithPath(cfg, "")
}

// OIDCLogoutWithPath removes the cached OIDC token entry from an explicit path.
func OIDCLogoutWithPath(cfg OIDCConfig, storePath string) error {
	if storePath == "" {
		var err error
		storePath, err = OIDCTokenStorePath()
		if err != nil {
			return err
		}
	}
	m, err := loadOIDCTokenMap(storePath)
	if err != nil {
		return err
	}
	key := oidcEntryKey(cfg)
	if _, ok := m[key]; !ok {
		return nil
	}
	delete(m, key)
	return saveOIDCTokenMap(storePath, m)
}

func randomOIDCToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func oidcPKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func decodeJWTPayload(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil
	}
	return claims
}

func jwtClaimString(token, key string) string {
	claims := decodeJWTPayload(token)
	if claims == nil {
		return ""
	}
	v, ok := claims[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func jwtExpiry(token string) (time.Time, bool) {
	claims := decodeJWTPayload(token)
	if claims == nil {
		return time.Time{}, false
	}
	expFloat, ok := claims["exp"].(float64)
	if !ok || expFloat <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(expFloat), 0).UTC(), true
}
