package main

import (
	"bytes"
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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

const cliAuthMaxBodySize = 64 * 1024

// StoredCLICredential holds a user-scoped revocable bearer token minted by a
// Candela server's BFF browser-to-CLI login flow (Option 3).
type StoredCLICredential struct {
	Remote      string    `json:"remote"`
	Token       string    `json:"token"`
	TokenID     string    `json:"token_id"`
	TokenPrefix string    `json:"token_prefix"`
	Name        string    `json:"name"`
	Email       string    `json:"email"`
	ExpiresAt   time.Time `json:"expires_at"`
	CreatedAt   time.Time `json:"created_at"`
}

func normalizeRemoteURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func cliCredentialsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolving home directory: %w", err)
	}
	return filepath.Join(home, ".config", "candela", "credentials.json"), nil
}

func loadCLICredentialsMap(path string) (map[string]*StoredCLICredential, error) {
	// #nosec G304 -- path is ~/.config/candela/credentials.json or test override
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]*StoredCLICredential{}, nil
		}
		return nil, fmt.Errorf("reading credentials file: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]*StoredCLICredential{}, nil
	}
	var m map[string]*StoredCLICredential
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing credentials file: %w", err)
	}
	if m == nil {
		m = map[string]*StoredCLICredential{}
	}
	return m, nil
}

func saveCLICredentialsMap(path string, m map[string]*StoredCLICredential) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating credentials dir: %w", err)
	}
	// #nosec G117 -- intentional persistent CLI token store with mode 0600
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding credentials file: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp credentials file: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp credentials file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("writing temp credentials file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("closing temp credentials file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replacing credentials file: %w", err)
	}
	return nil
}

func loadCLICredential(remote, path string) (*StoredCLICredential, error) {
	if path == "" {
		var err error
		path, err = cliCredentialsPath()
		if err != nil {
			return nil, err
		}
	}
	m, err := loadCLICredentialsMap(path)
	if err != nil {
		return nil, err
	}
	return m[normalizeRemoteURL(remote)], nil
}

func loadAllCLICredentials(path string) (map[string]*StoredCLICredential, error) {
	if path == "" {
		var err error
		path, err = cliCredentialsPath()
		if err != nil {
			return nil, err
		}
	}
	return loadCLICredentialsMap(path)
}

func hasCLICredential(remote string) bool {
	if normalizeRemoteURL(remote) == "" {
		return false
	}
	cred, err := loadCLICredential(remote, "")
	return err == nil && cred != nil && cred.Token != ""
}

type cliTokenSource struct {
	remote string
	path   string
}

func newCLITokenSource(remote, path string) oauth2.TokenSource {
	return &cliTokenSource{remote: normalizeRemoteURL(remote), path: path}
}

func (s *cliTokenSource) Token() (*oauth2.Token, error) {
	cred, err := loadCLICredential(s.remote, s.path)
	if err != nil {
		return nil, err
	}
	if cred == nil || cred.Token == "" {
		return nil, fmt.Errorf("no Candela CLI token found for %s — run: candela auth login", s.remote)
	}
	if !cred.ExpiresAt.IsZero() && !time.Now().UTC().Before(cred.ExpiresAt) {
		return nil, fmt.Errorf("candela CLI token expired for %s — run: candela auth login", s.remote)
	}
	return &oauth2.Token{
		AccessToken: cred.Token,
		TokenType:   "Bearer",
		Expiry:      cred.ExpiresAt,
	}, nil
}

type cliLoginOptions struct {
	HTTPClient  *http.Client
	OpenBrowser func(url string) error
	StorePath   string
	Output      io.Writer
}

func defaultTokenName() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return "candela-cli"
	}
	return "cli@" + strings.TrimSpace(host)
}

func loginCandelaCLI(ctx context.Context, remoteURL, name string, opts cliLoginOptions) (*StoredCLICredential, error) {
	remote := normalizeRemoteURL(remoteURL)
	if remote == "" {
		return nil, fmt.Errorf("remote URL is required (set remote in ~/.config/candela/config.yaml or pass --remote)")
	}
	parsed, err := url.Parse(remote)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("invalid remote URL: %q", remote)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		h := parsed.Hostname()
		if !strings.EqualFold(parsed.Scheme, "http") || (h != "127.0.0.1" && h != "localhost" && h != "::1") {
			return nil, fmt.Errorf("remote URL must use https (or http on loopback): %q", remote)
		}
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	storePath := opts.StorePath
	if storePath == "" {
		storePath, err = cliCredentialsPath()
		if err != nil {
			return nil, err
		}
	}
	openFn := opts.OpenBrowser
	if openFn == nil {
		openFn = openSystemBrowser
	}
	out := opts.Output
	if out == nil {
		out = os.Stdout
	}
	if strings.TrimSpace(name) == "" {
		name = defaultTokenName()
	}

	state, err := randomCLISecret(32)
	if err != nil {
		return nil, fmt.Errorf("generating state: %w", err)
	}
	verifier, err := randomCLISecret(32)
	if err != nil {
		return nil, fmt.Errorf("generating PKCE verifier: %w", err)
	}
	challenge := cliPKCEChallenge(verifier)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("starting loopback callback server: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errStr := q.Get("error"); errStr != "" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<html><body><h2>Login failed</h2><p>%s</p></body></html>", html.EscapeString(errStr))
			select {
			case errCh <- fmt.Errorf("server returned error: %s", errStr):
			default:
			}
			return
		}
		if !hmac.Equal([]byte(q.Get("state")), []byte(state)) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintln(w, "Invalid state parameter")
			select {
			case errCh <- errors.New("callback state mismatch"):
			default:
			}
			return
		}
		code := q.Get("code")
		if code == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintln(w, "Missing authorization code")
			select {
			case errCh <- errors.New("callback missing authorization code"):
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintln(w, "<html><body><h2>Candela CLI login successful</h2><p>You can close this tab and return to your terminal.</p></body></html>")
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

	loginParams := url.Values{}
	loginParams.Set("redirect_uri", redirectURI)
	loginParams.Set("state", state)
	loginParams.Set("code_challenge", challenge)
	loginParams.Set("code_challenge_method", "S256")
	loginParams.Set("name", name)
	loginURL := remote + "/auth/cli-login?" + loginParams.Encode()

	if err := openFn(loginURL); err != nil {
		_, _ = fmt.Fprintf(out, "Open this URL in your browser to sign in:\n  %s\n", loginURL)
	} else {
		_, _ = fmt.Fprintf(out, "Opening browser to sign in to %s...\nIf it does not open, visit:\n  %s\n", remote, loginURL)
	}

	var code string
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case cbErr := <-errCh:
		return nil, cbErr
	case code = <-codeCh:
	}

	payload, err := json.Marshal(map[string]string{
		"code":          code,
		"code_verifier": verifier,
		"redirect_uri":  redirectURI,
		"name":          name,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, remote+"/auth/cli-token", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("exchanging authorization code: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, cliAuthMaxBodySize))
	if err != nil {
		return nil, fmt.Errorf("reading token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token exchange failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tokenResp struct {
		Token       string    `json:"token"`
		ID          string    `json:"id"`
		TokenPrefix string    `json:"token_prefix"`
		Name        string    `json:"name"`
		Email       string    `json:"email"`
		ExpiresAt   time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("decoding token response: %w", err)
	}
	if tokenResp.Token == "" {
		return nil, errors.New("server returned empty CLI token")
	}

	cred := &StoredCLICredential{
		Remote:      remote,
		Token:       tokenResp.Token,
		TokenID:     tokenResp.ID,
		TokenPrefix: tokenResp.TokenPrefix,
		Name:        tokenResp.Name,
		Email:       tokenResp.Email,
		ExpiresAt:   tokenResp.ExpiresAt.UTC(),
		CreatedAt:   time.Now().UTC(),
	}

	m, err := loadCLICredentialsMap(storePath)
	if err != nil {
		return nil, err
	}
	m[remote] = cred
	if err := saveCLICredentialsMap(storePath, m); err != nil {
		return nil, err
	}
	return cred, nil
}

func logoutCandelaCLI(ctx context.Context, remoteURL string, httpClient *http.Client, storePath string) error {
	remote := normalizeRemoteURL(remoteURL)
	if remote == "" {
		return fmt.Errorf("remote URL is required")
	}
	if storePath == "" {
		var err error
		storePath, err = cliCredentialsPath()
		if err != nil {
			return err
		}
	}
	m, err := loadCLICredentialsMap(storePath)
	if err != nil {
		return err
	}
	cred := m[remote]
	if cred == nil {
		return nil
	}

	if cred.TokenID != "" && cred.Token != "" {
		if httpClient == nil {
			httpClient = &http.Client{Timeout: 10 * time.Second}
		}
		revokeURL := remote + "/api/v1/cli-tokens/" + url.PathEscape(cred.TokenID)
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodDelete, revokeURL, nil)
		if reqErr == nil {
			req.Header.Set("Authorization", "Bearer "+cred.Token)
			resp, doErr := httpClient.Do(req)
			if doErr == nil {
				_ = resp.Body.Close()
			}
		}
	}

	delete(m, remote)
	return saveCLICredentialsMap(storePath, m)
}

func randomCLISecret(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func cliPKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func openSystemBrowser(targetURL string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", targetURL).Start()
	case "linux":
		return exec.Command("xdg-open", targetURL).Start()
	case "windows":
		return exec.Command("cmd", "/c", "start", "", targetURL).Start()
	default:
		return fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
}
