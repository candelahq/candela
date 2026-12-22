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
	CLITokenStore  storage.CLITokenStore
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
		case "/auth/login", "/auth/callback", "/auth/logout", "/auth/cli-login", "/auth/cli-token":
			next.ServeHTTP(w, r)
			return
		case "/auth/me":
			if token := extractBearerToken(r); token != "" {
				if strings.HasPrefix(token, CLITokenPrefix) {
					if opts.CLITokenStore != nil {
						user, err := resolveCLIToken(r.Context(), token, opts.CLITokenStore, opts.UserStore)
						if err != nil {
							var forbiddenErr *ForbiddenError
							if errors.As(err, &forbiddenErr) {
								writeError(w, http.StatusForbidden, forbiddenErr.Error())
								return
							}
						} else if user != nil {
							r = r.WithContext(NewContext(r.Context(), user))
						}
					}
				} else if opts.Chain != nil {
					if user, err := opts.Chain.Resolve(r.Context(), token); err == nil && user != nil {
						if opts.UserStore != nil && !strings.HasSuffix(strings.ToLower(user.Email), ".gserviceaccount.com") {
							if rec, uErr := lookupLiveUser(r.Context(), opts.UserStore, user.ID, user.Email); uErr == nil && rec != nil {
								if rec.Status == storage.StatusInactive {
									writeError(w, http.StatusForbidden, "user account is inactive")
									return
								}
								if rec.Role != "" {
									user = withUserRoleClaim(user, rec.Role)
								}
							}
						}
						r = r.WithContext(NewContext(r.Context(), user))
					}
				}
			}
			next.ServeHTTP(w, r)
			return
		}

		isSelfService := selfServicePaths[r.URL.Path]

		// 1. Bearer token authentication (CLI tokens, OIDC JWTs, SAs, API callers).
		if token := extractBearerToken(r); token != "" {
			// User-scoped revocable CLI tokens bypass the resolver cache so
			// revocation and deactivation take effect immediately.
			if strings.HasPrefix(token, CLITokenPrefix) {
				user, err := resolveCLIToken(r.Context(), token, opts.CLITokenStore, opts.UserStore)
				if err != nil {
					var forbiddenErr *ForbiddenError
					if errors.As(err, &forbiddenErr) {
						slog.Warn("cli token auth forbidden", "error", err, "path", r.URL.Path)
						writeError(w, http.StatusForbidden, forbiddenErr.Error())
						return
					}
					slog.Warn("cli token auth failed", "error", err, "path", r.URL.Path)
					writeError(w, http.StatusUnauthorized, "invalid authentication token")
					return
				}
				slog.Debug("authenticated", "provider", user.Provider, "uid", user.ID, "email", user.Email, "path", r.URL.Path)
				next.ServeHTTP(w, r.WithContext(NewContext(r.Context(), user)))
				return
			}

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
		if opts.BFFEnabled && opts.SessionStore != nil {
			if c, err := r.Cookie(cookieName); err == nil && c.Value != "" {
				if csrfErr := CheckOriginCSRF(r, opts.AllowedOrigins); csrfErr != nil {
					slog.Warn("csrf origin check failed", "path", r.URL.Path, "error", csrfErr)
					writeError(w, http.StatusForbidden, csrfErr.Error())
					return
				}

				sess, err := opts.SessionStore.GetSession(r.Context(), HashSessionToken(c.Value))
				if err != nil {
					if !errors.Is(err, storage.ErrNotFound) {
						slog.Error("session lookup failed", "path", r.URL.Path, "error", err)
						writeError(w, http.StatusServiceUnavailable, "session store unavailable")
						return
					}
					writeError(w, http.StatusUnauthorized, "invalid or expired session")
					return
				}
				if sess == nil {
					writeError(w, http.StatusUnauthorized, "invalid or expired session")
					return
				}

				role := sess.Role
				if opts.UserStore != nil {
					rec, uErr := lookupLiveUser(r.Context(), opts.UserStore, sess.UserID, sess.Email)
					if uErr != nil {
						if errors.Is(uErr, storage.ErrNotFound) {
							if !isSelfService {
								slog.Warn("bff session user not registered — access denied",
									"user_id", sess.UserID, "email", sess.Email)
								writeError(w, http.StatusForbidden, "user not registered — contact your admin")
								return
							}
						} else {
							slog.Error("bff session user lookup failed", "user_id", sess.UserID, "error", uErr)
							writeError(w, http.StatusInternalServerError, "internal server error")
							return
						}
					} else if rec != nil {
						if rec.Status == storage.StatusInactive {
							writeError(w, http.StatusForbidden, "user account is inactive")
							return
						}
						if rec.Role != "" {
							role = rec.Role
						}
					}
				}

				user := &User{
					ID:       sess.UserID,
					Email:    sess.Email,
					Provider: "bff-session",
					Claims:   map[string]any{"role": role},
				}

				if opts.UserStore == nil && !isSelfService && !verifyRegistered(r.Context(), w, user, opts.UserAuth, opts.SAAllowlist) {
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

// withUserRoleClaim clones u and its Claims map before setting claims["role"],
// preventing data races on cached *Identity pointers returned by ResolverChain.
func withUserRoleClaim(u *User, role string) *User {
	cloned := *u
	claims := make(map[string]any, len(u.Claims)+1)
	for k, v := range u.Claims {
		claims[k] = v
	}
	claims["role"] = role
	cloned.Claims = claims
	return &cloned
}
