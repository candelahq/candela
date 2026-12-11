// Package taskbudgets provides an HTTP REST API handler for creating and
// deleting ephemeral per-task spend budgets enforced by the Candela proxy.
//
// Endpoints:
//
//	POST   /api/v1/task-budgets          — create a task budget
//	DELETE /api/v1/task-budgets/{taskID} — delete a task budget
package taskbudgets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/candelahq/candela/pkg/attribution"
	"github.com/candelahq/candela/pkg/auth"
	"github.com/candelahq/candela/pkg/storage"
)

const (
	collectionPath = "/api/v1/task-budgets"
	itemPrefix     = "/api/v1/task-budgets/"
	maxBodyBytes   = 64 << 10
	maxTTLSeconds  = math.MaxInt64 / int64(time.Second)
)

// Store defines the persistence operations required by the task-budgets handler.
type Store interface {
	CreateTaskBudget(ctx context.Context, budget *storage.TaskBudget) error
	GetTaskBudget(ctx context.Context, taskID string) (*storage.TaskBudget, error)
	DeleteTaskBudget(ctx context.Context, taskID string) error
	LogGlobalAction(ctx context.Context, entry *storage.AuditRecord) error
}

// UserLookup is the minimal interface for admin role checks.
type UserLookup interface {
	GetUser(ctx context.Context, id string) (*storage.UserRecord, error)
}

// SAAllowlist reports whether a service account email is authorized to manage task budgets.
type SAAllowlist interface {
	IsAllowed(email string) bool
}

// CacheInvalidator evicts stale entries from the task-spend cache on budget changes.
type CacheInvalidator interface {
	Invalidate(taskID string)
}

type createRequest struct {
	TaskID     string  `json:"task_id"`
	LimitUSD   float64 `json:"limit_usd"`
	UserID     string  `json:"user_id,omitempty"`
	ExpiresAt  string  `json:"expires_at,omitempty"`
	TTLSeconds *int64  `json:"ttl_seconds,omitempty"`
}

type deleteResponse struct {
	TaskID  string `json:"task_id"`
	Deleted bool   `json:"deleted"`
}

// Handler returns an http.HandlerFunc serving POST /api/v1/task-budgets and
// DELETE /api/v1/task-budgets/{taskID}.
//
// Authorization (fail-closed): caller must be an admin user or a service account
// on saAllowlist. Unauthenticated requests receive 401; unauthorized callers receive 403.
func Handler(store Store, users UserLookup, saAllowlist SAAllowlist, cache CacheInvalidator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller := auth.FromContext(r.Context())
		if caller == nil {
			jsonError(w, "authentication required", http.StatusUnauthorized)
			return
		}

		authorized, authErr := isAuthorized(r.Context(), caller, users, saAllowlist)
		if authErr != nil {
			slog.Error("taskbudgets: authorization lookup failed", "error", authErr)
			jsonError(w, "internal server error", http.StatusInternalServerError)
			return
		}
		if !authorized {
			jsonError(w, "admin or allowlisted automation service account required", http.StatusForbidden)
			return
		}

		if store == nil {
			slog.Error("taskbudgets: handler invoked with nil store")
			jsonError(w, "internal server error", http.StatusInternalServerError)
			return
		}

		switch r.Method {
		case http.MethodPost:
			handleCreate(w, r, store, cache, caller)
		case http.MethodDelete:
			handleDelete(w, r, store, cache, caller)
		default:
			jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

func isAuthorized(ctx context.Context, caller *auth.Identity, users UserLookup, saAllowlist SAAllowlist) (bool, error) {
	emailLower := strings.ToLower(strings.TrimSpace(caller.Email))
	if strings.HasSuffix(emailLower, ".gserviceaccount.com") {
		return saAllowlist != nil && saAllowlist.IsAllowed(emailLower), nil
	}
	if users == nil {
		return false, nil
	}
	record, err := users.GetUser(ctx, caller.EffectiveID())
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return record != nil && record.Role == storage.RoleAdmin, nil
}

func handleCreate(w http.ResponseWriter, r *http.Request, store Store, cache CacheInvalidator, caller *auth.Identity) {
	if r.URL.Path != collectionPath {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)

	var req createRequest
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			jsonError(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		jsonError(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		jsonError(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	if !attribution.IDPattern.MatchString(req.TaskID) {
		jsonError(w, "task_id must match ^[a-zA-Z0-9\\-._]{1,128}$", http.StatusBadRequest)
		return
	}
	if math.IsNaN(req.LimitUSD) || math.IsInf(req.LimitUSD, 0) || req.LimitUSD <= 0 {
		jsonError(w, "limit_usd must be a finite positive number", http.StatusBadRequest)
		return
	}

	now := time.Now().UTC()
	expiresAt, err := parseExpiry(req.ExpiresAt, req.TTLSeconds, now)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}

	userID := strings.ToLower(strings.TrimSpace(req.UserID))
	if userID == "" {
		userID = strings.ToLower(strings.TrimSpace(caller.EffectiveID()))
	}

	tb := &storage.TaskBudget{
		TaskID:    req.TaskID,
		UserID:    userID,
		LimitUSD:  req.LimitUSD,
		SpentUSD:  0,
		CreatedAt: now,
		ExpiresAt: expiresAt,
	}

	if err := store.CreateTaskBudget(r.Context(), tb); err != nil {
		if errors.Is(err, storage.ErrAlreadyExists) {
			jsonError(w, "task budget already exists", http.StatusConflict)
			return
		}
		slog.Error("taskbudgets: create failed", "task_id", req.TaskID, "error", err)
		jsonError(w, "internal server error", http.StatusInternalServerError)
		return
	}

	if cache != nil {
		cache.Invalidate(tb.TaskID)
	}

	details := fmt.Sprintf("limit_usd=%.6f user_id=%s", tb.LimitUSD, tb.UserID)
	if !tb.ExpiresAt.IsZero() {
		details += " expires_at=" + tb.ExpiresAt.Format(time.RFC3339)
	}
	logGlobalAction(r.Context(), store, tb.TaskID, caller.EffectiveID(), "create_task_budget", details)

	slog.Info("task budget created",
		"task_id", tb.TaskID,
		"user_id", tb.UserID,
		"limit_usd", tb.LimitUSD,
		"actor", caller.EffectiveID(),
	)

	writeJSON(w, http.StatusCreated, tb)
}

func handleDelete(w http.ResponseWriter, r *http.Request, store Store, cache CacheInvalidator, caller *auth.Identity) {
	taskID, ok := extractDeleteTaskID(r.URL.Path)
	if !ok {
		jsonError(w, "invalid task_id", http.StatusBadRequest)
		return
	}

	if err := store.DeleteTaskBudget(r.Context(), taskID); err != nil {
		slog.Error("taskbudgets: delete failed", "task_id", taskID, "error", err)
		jsonError(w, "internal server error", http.StatusInternalServerError)
		return
	}

	if cache != nil {
		cache.Invalidate(taskID)
	}

	logGlobalAction(r.Context(), store, taskID, caller.EffectiveID(), "delete_task_budget", "")

	slog.Info("task budget deleted",
		"task_id", taskID,
		"actor", caller.EffectiveID(),
	)

	writeJSON(w, http.StatusOK, deleteResponse{
		TaskID:  taskID,
		Deleted: true,
	})
}

func extractDeleteTaskID(path string) (string, bool) {
	if !strings.HasPrefix(path, itemPrefix) {
		return "", false
	}
	taskID := strings.TrimPrefix(path, itemPrefix)
	if taskID == "" || strings.Contains(taskID, "/") || !attribution.IDPattern.MatchString(taskID) {
		return "", false
	}
	return taskID, true
}

func parseExpiry(rawExpiresAt string, ttlSeconds *int64, now time.Time) (time.Time, error) {
	trimmedExpires := strings.TrimSpace(rawExpiresAt)
	if trimmedExpires != "" && ttlSeconds != nil {
		return time.Time{}, errors.New("cannot specify both expires_at and ttl_seconds")
	}
	if trimmedExpires != "" {
		parsed, err := time.Parse(time.RFC3339Nano, trimmedExpires)
		if err != nil {
			return time.Time{}, errors.New("expires_at must be a valid RFC3339 timestamp")
		}
		utc := parsed.UTC()
		if !utc.After(now) {
			return time.Time{}, errors.New("expires_at must be in the future")
		}
		if utc.Year() > 9999 {
			return time.Time{}, errors.New("expires_at must not exceed year 9999 in UTC")
		}
		return utc, nil
	}
	if ttlSeconds != nil {
		if *ttlSeconds <= 0 || *ttlSeconds > maxTTLSeconds {
			return time.Time{}, errors.New("ttl_seconds must be positive")
		}
		expiresAt := now.UTC().Add(time.Duration(*ttlSeconds) * time.Second).UTC()
		if expiresAt.Year() > 9999 {
			return time.Time{}, errors.New("ttl_seconds exceeds maximum expiry year 9999")
		}
		return expiresAt, nil
	}
	return time.Time{}, nil
}

func logGlobalAction(ctx context.Context, store Store, taskID, actor, action, details string) {
	err := store.LogGlobalAction(ctx, &storage.AuditRecord{
		UserID:     taskID,
		ActorEmail: actor,
		Action:     action,
		Details:    details,
		Timestamp:  time.Now().UTC(),
	})
	if err != nil {
		slog.Warn("taskbudgets: audit log write failed",
			"action", action,
			"task_id", taskID,
			"error", err,
		)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Error("taskbudgets: failed to encode response", "error", err)
	}
}

func jsonError(w http.ResponseWriter, msg string, code int) {
	writeJSON(w, code, map[string]string{"error": msg})
}
