package auth

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/candelahq/candela/pkg/storage"
)

// ChainMiddlewareOptions configures ChainAuthMiddlewareWithOptions.
type ChainMiddlewareOptions struct {
	Chain          *ResolverChain
	UserAuth       UserAuthorizer
	UserStore      storage.UserStore
	SAAllowlist    *ServiceAccountAllowlist
	SessionStore   storage.SessionStore
	CookieName     string
	AllowedOrigins []string
	Provision      ProvisionConfig
	BFFEnabled     bool
	DevMode        bool
}

// ChainAuthMiddleware validates bearer tokens using a pre-built ResolverChain.
// This is the config-driven alternative to FirebaseAuthMiddleware — it works
// with any combination of resolvers (OIDC, Firebase, Google, etc.).
func ChainAuthMiddleware(next http.Handler, chain *ResolverChain, userAuth UserAuthorizer, saAllowlist *ServiceAccountAllowlist, devMode bool) http.Handler {
	return ChainAuthMiddlewareWithOptions(next, ChainMiddlewareOptions{
		Chain:       chain,
		UserAuth:    userAuth,
		SAAllowlist: saAllowlist,
		DevMode:     devMode,
	})
}

// ChainAuthMiddlewareWithOptions validates Bearer tokens or BFF session cookies,
// enforces Origin/Referer CSRF checks on unsafe cookie-authenticated requests,
// and optionally auto-provisions human OIDC users on first request.
func ChainAuthMiddlewareWithOptions(next http.Handler, opts ChainMiddlewareOptions) http.Handler {
	cookieName := opts.CookieName
	if cookieName == "" {
		cookieName = defaultBFFCookieName
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(WithDevMode(r.Context(), opts.DevMode))

		// Skip auth for health checks (liveness + readiness) and unauthenticated BFF endpoints.
		switch r.URL.Path {
		case "/healthz", "/readyz", "/catalog/healthz":
			next.ServeHTTP(w, r)
			return
		case "/auth/login", "/auth/callback", "/auth/me", "/auth/logout":
			next.ServeHTTP(w, r)
			return
		}

		isSelfService := selfServicePaths[r.URL.Path]

		// 1. Bearer token authentication (CLI, SAs, API callers).
		if token := extractBearerToken(r); token != "" {
			if opts.Chain == nil {
				if opts.DevMode {
					user := &User{ID: "dev-admin", Email: "admin@localhost", Provider: "dev"}
					next.ServeHTTP(w, r.WithContext(NewContext(r.Context(), user)))
					return
				}
				writeError(w, http.StatusUnauthorized, "authentication chain not configured")
				return
			}

			user, err := opts.Chain.Resolve(r.Context(), token)
			if err != nil {
				var forbiddenErr *ForbiddenError
				if errors.As(err, &forbiddenErr) {
					slog.Warn("auth forbidden", "error", err, "path", r.URL.Path)
					writeError(w, http.StatusForbidden, forbiddenErr.Error())
					return
				}
				slog.Warn("auth failed", "error", err, "path", r.URL.Path)
				writeError(w, http.StatusUnauthorized, "invalid authentication token")
				return
			}

			if opts.UserStore != nil && opts.Provision.AutoProvisionUsers &&
				user.Provider != "dev" && !strings.HasSuffix(strings.ToLower(user.Email), ".gserviceaccount.com") {
				if _, provErr := EnsureProvisionedUser(r.Context(), opts.UserStore, user, opts.Provision); provErr != nil {
					var forbiddenErr *ForbiddenError
					if errors.As(provErr, &forbiddenErr) {
						writeError(w, http.StatusForbidden, forbiddenErr.Error())
						return
					}
					slog.Error("auto-provision failed", "email", user.Email, "error", provErr)
					writeError(w, http.StatusInternalServerError, "internal server error")
					return
				}
			} else if !isSelfService && !verifyRegistered(r.Context(), w, user, opts.UserAuth, opts.SAAllowlist) {
				return
			}

			slog.Debug("authenticated", "provider", user.Provider, "uid", user.ID, "email", user.Email, "path", r.URL.Path)
			next.ServeHTTP(w, r.WithContext(NewContext(r.Context(), user)))
			return
		}

		// 2. Server-side BFF session cookie authentication.
		if opts.SessionStore != nil {
			if c, err := r.Cookie(cookieName); err == nil && c.Value != "" {
				if csrfErr := CheckOriginCSRF(r, opts.AllowedOrigins); csrfErr != nil {
					slog.Warn("csrf origin check failed", "path", r.URL.Path, "error", csrfErr)
					writeError(w, http.StatusForbidden, csrfErr.Error())
					return
				}

				sess, err := opts.SessionStore.GetSession(r.Context(), HashSessionToken(c.Value))
				if err != nil || sess == nil {
					writeError(w, http.StatusUnauthorized, "invalid or expired session")
					return
				}

				user := &User{
					ID:       sess.UserID,
					Email:    sess.Email,
					Provider: "bff-session",
					Claims:   map[string]any{"role": sess.Role},
				}

				if !isSelfService && !verifyRegistered(r.Context(), w, user, opts.UserAuth, opts.SAAllowlist) {
					return
				}

				next.ServeHTTP(w, r.WithContext(NewContext(r.Context(), user)))
				return
			}
		}

		// 3. Dev mode fallback (only when dev_mode=true and no credentials presented).
		if opts.DevMode {
			user := &User{ID: "dev-admin", Email: "admin@localhost", Provider: "dev"}
			next.ServeHTTP(w, r.WithContext(NewContext(r.Context(), user)))
			return
		}

		slog.Warn("missing authentication", "path", r.URL.Path)
		writeError(w, http.StatusUnauthorized, "missing authentication")
	})
}
