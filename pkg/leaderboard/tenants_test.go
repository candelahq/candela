package leaderboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/auth"
	"github.com/candelahq/candela/pkg/storage"
)

type mockSpanReader struct {
	storage.SpanReader
	tenants   []storage.TenantUsageSummary
	err       error
	lastQuery storage.UsageQuery
	lastLimit int
	called    bool
}

func (m *mockSpanReader) GetTenantLeaderboard(_ context.Context, q storage.UsageQuery, limit int) ([]storage.TenantUsageSummary, error) {
	m.called = true
	m.lastQuery = q
	m.lastLimit = limit
	if m.err != nil {
		return nil, m.err
	}
	return m.tenants, nil
}

type mockUserStore struct {
	storage.UserStore
	byEmail map[string]*storage.UserRecord
	byID    map[string]*storage.UserRecord
}

func (m *mockUserStore) GetUserByEmail(_ context.Context, email string) (*storage.UserRecord, error) {
	if u, ok := m.byEmail[email]; ok {
		return u, nil
	}
	return nil, storage.ErrNotFound
}

func (m *mockUserStore) GetUser(_ context.Context, id string) (*storage.UserRecord, error) {
	if u, ok := m.byID[id]; ok {
		return u, nil
	}
	return nil, storage.ErrNotFound
}

func TestHandler_AuthAndRBAC(t *testing.T) {
	reader := &mockSpanReader{}
	users := &mockUserStore{
		byEmail: map[string]*storage.UserRecord{
			"dev@example.com":   {ID: "dev-1", Email: "dev@example.com", Role: storage.RoleDeveloper},
			"admin@example.com": {ID: "admin-1", Email: "admin@example.com", Role: storage.RoleAdmin},
		},
		byID: map[string]*storage.UserRecord{
			"admin-uid": {ID: "admin-uid", Email: "id-only@example.com", Role: storage.RoleAdmin},
		},
	}

	h := Handler(reader, users)

	t.Run("unauthenticated returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("dev mode allows unauthenticated", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants", nil)
		req = req.WithContext(auth.WithDevMode(req.Context(), true))
		rec := httptest.NewRecorder()
		Handler(reader, nil).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("developer returns 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants", nil)
		req = req.WithContext(auth.NewContext(req.Context(), &auth.User{ID: "dev-1", Email: "dev@example.com"}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("admin by email returns 200", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants", nil)
		req = req.WithContext(auth.NewContext(req.Context(), &auth.User{ID: "any", Email: "admin@example.com"}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("admin by ID fallback returns 200", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants", nil)
		req = req.WithContext(auth.NewContext(req.Context(), &auth.User{ID: "admin-uid", Email: "missing@example.com"}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("nil user store in non-dev mode returns 503", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants", nil)
		req = req.WithContext(auth.NewContext(req.Context(), &auth.User{ID: "admin-1", Email: "admin@example.com"}))
		rec := httptest.NewRecorder()
		Handler(reader, nil).ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestHandler_ResponseAndQueryParams(t *testing.T) {
	users := &mockUserStore{
		byEmail: map[string]*storage.UserRecord{
			"admin@example.com": {ID: "admin-1", Email: "admin@example.com", Role: storage.RoleAdmin},
		},
	}

	adminCtx := func(r *http.Request) *http.Request {
		return r.WithContext(auth.NewContext(r.Context(), &auth.User{ID: "admin-1", Email: "admin@example.com"}))
	}

	t.Run("returns ranked tenants JSON with snake_case keys", func(t *testing.T) {
		reader := &mockSpanReader{
			tenants: []storage.TenantUsageSummary{
				{
					TenantID:     "acme-corp",
					CallCount:    42,
					TotalTokens:  12000,
					CostUSD:      3.5,
					AvgLatencyMs: 210.5,
					TopModel:     "gemini-2.5-pro",
				},
			},
		}
		h := Handler(reader, users)
		start := "2026-12-01T00:00:00.000Z"
		end := "2026-12-10T12:30:00.000Z"
		req := adminCtx(httptest.NewRequest(
			http.MethodGet,
			"/api/v1/leaderboard/tenants?limit=50&projectId=proj-1&startTime="+start+"&endTime="+end,
			nil,
		))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		if !reader.called {
			t.Fatal("expected GetTenantLeaderboard to be called")
		}
		if reader.lastLimit != 50 {
			t.Errorf("limit = %d, want 50", reader.lastLimit)
		}
		if reader.lastQuery.ProjectID != "proj-1" {
			t.Errorf("projectID = %q, want proj-1", reader.lastQuery.ProjectID)
		}
		wantStart, _ := time.Parse(time.RFC3339Nano, start)
		wantEnd, _ := time.Parse(time.RFC3339Nano, end)
		if !reader.lastQuery.StartTime.Equal(wantStart) {
			t.Errorf("start = %v, want %v", reader.lastQuery.StartTime, wantStart)
		}
		if !reader.lastQuery.EndTime.Equal(wantEnd) {
			t.Errorf("end = %v, want %v", reader.lastQuery.EndTime, wantEnd)
		}

		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if body["count"] != float64(1) {
			t.Errorf("count = %v, want 1", body["count"])
		}
		tenantsSlice, ok := body["tenants"].([]any)
		if !ok || len(tenantsSlice) != 1 {
			t.Fatalf("tenants = %T %v, want len 1", body["tenants"], body["tenants"])
		}
		first := tenantsSlice[0].(map[string]any)
		if first["tenant_id"] != "acme-corp" || first["cost_usd"] != 3.5 || first["top_model"] != "gemini-2.5-pro" {
			t.Errorf("unexpected tenant payload: %#v", first)
		}
	})

	t.Run("nil tenants serializes as empty array", func(t *testing.T) {
		reader := &mockSpanReader{tenants: nil}
		req := adminCtx(httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants", nil))
		rec := httptest.NewRecorder()
		Handler(reader, users).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"tenants":[]`) {
			t.Errorf("expected empty tenants array, got %s", rec.Body.String())
		}
	})

	t.Run("clamps limit to 100", func(t *testing.T) {
		reader := &mockSpanReader{}
		req := adminCtx(httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants?limit=999", nil))
		rec := httptest.NewRecorder()
		Handler(reader, users).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if reader.lastLimit != 100 {
			t.Errorf("limit = %d, want 100", reader.lastLimit)
		}
	})

	t.Run("rejects invalid params and methods", func(t *testing.T) {
		reader := &mockSpanReader{}
		h := Handler(reader, users)

		cases := []struct {
			name   string
			method string
			url    string
			status int
		}{
			{"post disallowed", http.MethodPost, "/api/v1/leaderboard/tenants", http.StatusMethodNotAllowed},
			{"bad limit", http.MethodGet, "/api/v1/leaderboard/tenants?limit=abc", http.StatusBadRequest},
			{"zero limit", http.MethodGet, "/api/v1/leaderboard/tenants?limit=0", http.StatusBadRequest},
			{"bad startTime", http.MethodGet, "/api/v1/leaderboard/tenants?startTime=nope", http.StatusBadRequest},
			{"bad endTime", http.MethodGet, "/api/v1/leaderboard/tenants?endTime=nope", http.StatusBadRequest},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := adminCtx(httptest.NewRequest(tc.method, tc.url, nil))
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != tc.status {
					t.Errorf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
				}
			})
		}
	})

	t.Run("storage error returns 500", func(t *testing.T) {
		reader := &mockSpanReader{err: errors.New("doris unavailable")}
		req := adminCtx(httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants", nil))
		rec := httptest.NewRecorder()
		Handler(reader, users).ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("nil reader returns 503", func(t *testing.T) {
		req := adminCtx(httptest.NewRequest(http.MethodGet, "/api/v1/leaderboard/tenants", nil))
		rec := httptest.NewRecorder()
		Handler(nil, users).ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})
}
