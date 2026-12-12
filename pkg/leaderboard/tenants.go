// Package leaderboard provides REST API handlers for leaderboard views.
//
// Endpoint:
//
//	GET /api/v1/leaderboard/tenants — per-tenant LLM cost leaderboard (admin-only)
package leaderboard

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/candelahq/candela/pkg/auth"
	"github.com/candelahq/candela/pkg/storage"
)

const (
	defaultLimit  = 20
	maxLimit      = 100
	defaultWindow = 30 * 24 * time.Hour
)

type tenantLeaderboardResponse struct {
	Tenants []storage.TenantUsageSummary `json:"tenants"`
	Count   int                          `json:"count"`
}

// Handler returns an http.HandlerFunc serving GET /api/v1/leaderboard/tenants.
// Access is restricted to admin (or owner) users.
func Handler(reader storage.SpanReader, users storage.UserStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		ctx := r.Context()
		devMode := auth.DevModeFromContext(ctx)
		caller := auth.FromContext(ctx)
		if caller == nil {
			if !devMode {
				writeJSONError(w, http.StatusUnauthorized, "authentication required")
				return
			}
		} else {
			if users == nil {
				if !devMode {
					writeJSONError(w, http.StatusServiceUnavailable, "user store unavailable")
					return
				}
			} else if !isAdminCaller(r, users, caller) {
				writeJSONError(w, http.StatusForbidden, "tenant leaderboard is admin-only")
				return
			}
		}

		if reader == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "span reader unavailable")
			return
		}

		query, limit, errMsg := parseTenantQuery(r)
		if errMsg != "" {
			writeJSONError(w, http.StatusBadRequest, errMsg)
			return
		}

		tenants, err := reader.GetTenantLeaderboard(ctx, query, limit)
		if err != nil {
			slog.Error("failed to query tenant leaderboard",
				"project_id", query.ProjectID,
				"limit", limit,
				"error", err,
			)
			writeJSONError(w, http.StatusInternalServerError, "failed to query tenant leaderboard")
			return
		}

		if tenants == nil {
			tenants = []storage.TenantUsageSummary{}
		}

		writeJSON(w, http.StatusOK, tenantLeaderboardResponse{
			Tenants: tenants,
			Count:   len(tenants),
		})
	}
}

func isAdminCaller(r *http.Request, users storage.UserStore, caller *auth.User) bool {
	ctx := r.Context()
	var record *storage.UserRecord
	var err error

	if caller.Email != "" {
		record, err = users.GetUserByEmail(ctx, caller.Email)
	}
	if (err != nil || record == nil) && caller.ID != "" {
		record, err = users.GetUser(ctx, caller.ID)
	}
	if err != nil || record == nil {
		return false
	}
	role := strings.ToLower(record.Role)
	return role == storage.RoleAdmin || role == "owner"
}

func parseTenantQuery(r *http.Request) (storage.UsageQuery, int, string) {
	q := r.URL.Query()

	limit := defaultLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			return storage.UsageQuery{}, 0, "limit must be a positive integer"
		}
		if parsed > maxLimit {
			parsed = maxLimit
		}
		limit = parsed
	}

	projectID := q.Get("projectId")
	if projectID == "" {
		projectID = q.Get("project_id")
	}

	var startTime, endTime time.Time
	if rawEnd := strings.TrimSpace(q.Get("endTime")); rawEnd != "" {
		parsed, err := time.Parse(time.RFC3339Nano, rawEnd)
		if err != nil {
			return storage.UsageQuery{}, 0, "invalid endTime: expected RFC3339 timestamp"
		}
		endTime = parsed.UTC()
	} else {
		endTime = time.Now().UTC()
	}

	if rawStart := strings.TrimSpace(q.Get("startTime")); rawStart != "" {
		parsed, err := time.Parse(time.RFC3339Nano, rawStart)
		if err != nil {
			return storage.UsageQuery{}, 0, "invalid startTime: expected RFC3339 timestamp"
		}
		startTime = parsed.UTC()
	} else {
		startTime = endTime.Add(-defaultWindow)
	}

	return storage.UsageQuery{
		ProjectID: projectID,
		StartTime: startTime,
		EndTime:   endTime,
	}, limit, ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("leaderboard: failed to encode JSON response", "error", err)
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
