package taskbudgets_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/auth"
	"github.com/candelahq/candela/pkg/billing"
	"github.com/candelahq/candela/pkg/costcalc"
	"github.com/candelahq/candela/pkg/proxy"
	"github.com/candelahq/candela/pkg/storage"
	"github.com/candelahq/candela/pkg/storage/sqlite"
	"github.com/candelahq/candela/pkg/taskbudgets"
	"github.com/candelahq/candela/pkg/taskspend"
)

type mockStore struct {
	budgets     map[string]*storage.TaskBudget
	createErr   error
	getErr      error
	deleteErr   error
	auditErr    error
	auditEvents []*storage.AuditRecord
}

func newMockStore() *mockStore {
	return &mockStore{
		budgets: make(map[string]*storage.TaskBudget),
	}
}

func (m *mockStore) CreateTaskBudget(_ context.Context, budget *storage.TaskBudget) error {
	if m.createErr != nil {
		return m.createErr
	}
	if _, exists := m.budgets[budget.TaskID]; exists {
		return fmt.Errorf("mock: %w: %s", storage.ErrAlreadyExists, budget.TaskID)
	}
	cp := *budget
	m.budgets[budget.TaskID] = &cp
	return nil
}

func (m *mockStore) GetTaskBudget(_ context.Context, taskID string) (*storage.TaskBudget, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	b, ok := m.budgets[taskID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	cp := *b
	return &cp, nil
}

func (m *mockStore) DeleteTaskBudget(_ context.Context, taskID string) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	delete(m.budgets, taskID)
	return nil
}

func (m *mockStore) LogGlobalAction(_ context.Context, entry *storage.AuditRecord) error {
	if m.auditErr != nil {
		return m.auditErr
	}
	cp := *entry
	m.auditEvents = append(m.auditEvents, &cp)
	return nil
}

type mockUserLookup struct {
	users map[string]*storage.UserRecord
	err   error
}

func (m *mockUserLookup) GetUser(_ context.Context, id string) (*storage.UserRecord, error) {
	if m.err != nil {
		return nil, m.err
	}
	u, ok := m.users[id]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return u, nil
}

type spyCache struct {
	invalidated []string
}

func (s *spyCache) Invalidate(taskID string) {
	s.invalidated = append(s.invalidated, taskID)
}

func execReq(h http.Handler, method, target string, body string, caller *auth.Identity) *httptest.ResponseRecorder {
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, bodyReader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if caller != nil {
		req = req.WithContext(auth.NewContext(req.Context(), caller))
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestHandler_AuthAndAuthz(t *testing.T) {
	const (
		automationSA = "factory-worker@azra-dev.iam.gserviceaccount.com"
		proxyOnlySA  = "forwarder@azra-dev.iam.gserviceaccount.com"
		adminEmail   = "admin@azra.ai"
		devEmail     = "dev@azra.ai"
	)

	store := newMockStore()
	users := &mockUserLookup{
		users: map[string]*storage.UserRecord{
			adminEmail: {ID: adminEmail, Email: adminEmail, Role: storage.RoleAdmin},
			devEmail:   {ID: devEmail, Email: devEmail, Role: storage.RoleDeveloper},
			// Defense-in-depth: even if a user doc existed for a non-allowlisted SA, it must not authorize.
			proxyOnlySA: {ID: proxyOnlySA, Email: proxyOnlySA, Role: storage.RoleAdmin},
		},
	}
	saAllowlist := auth.NewServiceAccountAllowlist([]string{automationSA})
	h := taskbudgets.Handler(store, users, saAllowlist, nil)

	t.Run("unauthenticated returns 401", func(t *testing.T) {
		rr := execReq(h, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-1","limit_usd":1.0}`, nil)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("developer user returns 403", func(t *testing.T) {
		caller := &auth.Identity{ID: "dev-uid", Email: devEmail}
		rr := execReq(h, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-1","limit_usd":1.0}`, caller)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("unlisted service account returns 403", func(t *testing.T) {
		caller := &auth.Identity{ID: "sa-sub", Email: proxyOnlySA}
		rr := execReq(h, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-1","limit_usd":1.0}`, caller)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("nil SA allowlist denies service account", func(t *testing.T) {
		noSAHandler := taskbudgets.Handler(store, users, nil, nil)
		caller := &auth.Identity{ID: "sa-sub", Email: automationSA}
		rr := execReq(noSAHandler, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-1","limit_usd":1.0}`, caller)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("user lookup transient error fails closed with 500", func(t *testing.T) {
		errUsers := &mockUserLookup{err: errors.New("firestore unavailable")}
		errHandler := taskbudgets.Handler(store, errUsers, saAllowlist, nil)
		caller := &auth.Identity{ID: "admin-uid", Email: adminEmail}
		rr := execReq(errHandler, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-1","limit_usd":1.0}`, caller)
		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("allowlisted automation SA succeeds", func(t *testing.T) {
		caller := &auth.Identity{ID: "sa-sub", Email: automationSA}
		rr := execReq(h, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-sa-1","limit_usd":0.25}`, caller)
		if rr.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
		}
		var got storage.TaskBudget
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.TaskID != "run-sa-1" || got.UserID != automationSA || got.LimitUSD != 0.25 {
			t.Errorf("unexpected response: %+v", got)
		}
	})

	t.Run("admin user succeeds and normalizes mixed-case user_id", func(t *testing.T) {
		caller := &auth.Identity{ID: "admin-uid", Email: adminEmail}
		rr := execReq(h, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-admin-1","limit_usd":2.5,"user_id":"  Worker@Azra.AI  "}`, caller)
		if rr.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
		}
		var got storage.TaskBudget
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.UserID != "worker@azra.ai" {
			t.Errorf("response UserID = %q, want worker@azra.ai", got.UserID)
		}
		stored, err := store.GetTaskBudget(context.Background(), "run-admin-1")
		if err != nil {
			t.Fatalf("store.GetTaskBudget: %v", err)
		}
		if stored.UserID != "worker@azra.ai" {
			t.Errorf("stored UserID = %q, want worker@azra.ai", stored.UserID)
		}
	})
}

func TestHandler_ValidationAndConflicts(t *testing.T) {
	store := newMockStore()
	cache := &spyCache{}
	adminEmail := "admin@azra.ai"
	users := &mockUserLookup{
		users: map[string]*storage.UserRecord{
			adminEmail: {ID: adminEmail, Email: adminEmail, Role: storage.RoleAdmin},
		},
	}
	admin := &auth.Identity{ID: "admin-uid", Email: adminEmail}
	h := taskbudgets.Handler(store, users, nil, cache)

	badPosts := []struct {
		name string
		path string
		body string
		want int
	}{
		{"invalid JSON", "/api/v1/task-budgets", `{bad`, http.StatusBadRequest},
		{"trailing JSON", "/api/v1/task-budgets", `{"task_id":"run-x","limit_usd":1}{}`, http.StatusBadRequest},
		{"empty task_id", "/api/v1/task-budgets", `{"task_id":"","limit_usd":1}`, http.StatusBadRequest},
		{"slash in task_id", "/api/v1/task-budgets", `{"task_id":"a/b","limit_usd":1}`, http.StatusBadRequest},
		{"too long task_id", "/api/v1/task-budgets", fmt.Sprintf(`{"task_id":%q,"limit_usd":1}`, strings.Repeat("a", 129)), http.StatusBadRequest},
		{"zero limit", "/api/v1/task-budgets", `{"task_id":"run-x","limit_usd":0}`, http.StatusBadRequest},
		{"negative limit", "/api/v1/task-budgets", `{"task_id":"run-x","limit_usd":-5}`, http.StatusBadRequest},
		{"both expires_at and ttl_seconds", "/api/v1/task-budgets", fmt.Sprintf(`{"task_id":"run-x","limit_usd":1,"expires_at":%q,"ttl_seconds":60}`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339)), http.StatusBadRequest},
		{"invalid expires_at", "/api/v1/task-budgets", `{"task_id":"run-x","limit_usd":1,"expires_at":"not-a-date"}`, http.StatusBadRequest},
		{"past expires_at", "/api/v1/task-budgets", fmt.Sprintf(`{"task_id":"run-x","limit_usd":1,"expires_at":%q}`, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)), http.StatusBadRequest},
		{"year 10000 after UTC normalization", "/api/v1/task-budgets", `{"task_id":"run-x","limit_usd":1,"expires_at":"9999-12-31T23:59:59-01:00"}`, http.StatusBadRequest},
		{"zero ttl_seconds", "/api/v1/task-budgets", `{"task_id":"run-x","limit_usd":1,"ttl_seconds":0}`, http.StatusBadRequest},
		{"negative ttl_seconds", "/api/v1/task-budgets", `{"task_id":"run-x","limit_usd":1,"ttl_seconds":-10}`, http.StatusBadRequest},
		{"extra path segment on POST", "/api/v1/task-budgets/extra", `{"task_id":"run-x","limit_usd":1}`, http.StatusNotFound},
	}

	for _, tc := range badPosts {
		t.Run(tc.name, func(t *testing.T) {
			rr := execReq(h, http.MethodPost, tc.path, tc.body, admin)
			if rr.Code != tc.want {
				t.Errorf("status = %d, want %d; body=%s", rr.Code, tc.want, rr.Body.String())
			}
		})
	}

	t.Run("oversized body returns 413", func(t *testing.T) {
		big := fmt.Sprintf(`{"task_id":"run-big","limit_usd":1,"user_id":%q}`, strings.Repeat("a", 70<<10))
		rr := execReq(h, http.MethodPost, "/api/v1/task-budgets", big, admin)
		if rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("max valid year 9999 UTC expires_at succeeds", func(t *testing.T) {
		rr := execReq(h, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-max-year","limit_usd":1.0,"expires_at":"9999-12-31T23:59:59Z"}`, admin)
		if rr.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
		}
		var created storage.TaskBudget
		if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
			t.Fatalf("unmarshal 9999 expiry: %v", err)
		}
		if created.ExpiresAt.UTC().Year() != 9999 {
			t.Errorf("ExpiresAt = %v, want year 9999", created.ExpiresAt)
		}
	})

	t.Run("ttl_seconds creates future expiry and duplicate returns 409", func(t *testing.T) {
		rr1 := execReq(h, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-ttl","limit_usd":1.5,"ttl_seconds":600}`, admin)
		if rr1.Code != http.StatusCreated {
			t.Fatalf("create status = %d, want 201; body=%s", rr1.Code, rr1.Body.String())
		}
		var created storage.TaskBudget
		if err := json.Unmarshal(rr1.Body.Bytes(), &created); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if created.ExpiresAt.Sub(created.CreatedAt) != 600*time.Second {
			t.Errorf("ttl delta = %v, want 10m", created.ExpiresAt.Sub(created.CreatedAt))
		}

		rr2 := execReq(h, http.MethodPost, "/api/v1/task-budgets", `{"task_id":"run-ttl","limit_usd":1.5}`, admin)
		if rr2.Code != http.StatusConflict {
			t.Fatalf("duplicate status = %d, want 409; body=%s", rr2.Code, rr2.Body.String())
		}
	})

	t.Run("delete validation, invalidation, and method guard", func(t *testing.T) {
		badDeletes := []string{
			"/api/v1/task-budgets/",
			"/api/v1/task-budgets/a/b",
			"/api/v1/task-budgets/run-ttl/",
			"/api/v1/task-budgets/bad$id",
			"/api/v1/task-budgets/" + strings.Repeat("x", 129),
		}
		for _, p := range badDeletes {
			rr := execReq(h, http.MethodDelete, p, "", admin)
			if rr.Code != http.StatusBadRequest {
				t.Errorf("DELETE %q status = %d, want 400; body=%s", p, rr.Code, rr.Body.String())
			}
		}

		rrGet := execReq(h, http.MethodGet, "/api/v1/task-budgets/run-ttl", "", admin)
		if rrGet.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET status = %d, want 405", rrGet.Code)
		}

		rrDel := execReq(h, http.MethodDelete, "/api/v1/task-budgets/run-ttl", "", admin)
		if rrDel.Code != http.StatusOK {
			t.Fatalf("DELETE status = %d, want 200; body=%s", rrDel.Code, rrDel.Body.String())
		}
		if _, exists := store.budgets["run-ttl"]; exists {
			t.Error("expected run-ttl to be deleted from store")
		}
		if len(cache.invalidated) < 2 || cache.invalidated[len(cache.invalidated)-1] != "run-ttl" {
			t.Errorf("expected cache invalidation for run-ttl, got %v", cache.invalidated)
		}
		if len(store.auditEvents) != 3 {
			t.Errorf("expected 3 audit records, got %d", len(store.auditEvents))
		}
	})
}

func TestTaskBudgets_EndToEndWithProxyAndSQLite(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "e2e-task-budgets.db")
	sqStore, err := sqlite.NewUserStore(dbPath)
	if err != nil {
		t.Fatalf("NewUserStore: %v", err)
	}
	defer func() { _ = sqStore.Close() }()

	const (
		automationSA = "factory-worker@azra-dev.iam.gserviceaccount.com"
		forwarderSA  = "iap-forwarder@azra-dev.iam.gserviceaccount.com"
		taskID       = "factory-run-001"
	)

	// Upstream mock simulates Gemini native generateContent returning usage that
	// costs > $0.10 so a single call consumes the $0.10 task cap.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// gemini-2.5-pro pricing: prompt $1.25/1M, output $10.00/1M -> 40k in ($0.05) + 10k out ($0.10) = $0.15
		_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"modelVersion":"gemini-2.5-pro","usageMetadata":{"promptTokenCount":40000,"candidatesTokenCount":10000,"totalTokenCount":50000}}`)
	}))
	defer upstream.Close()

	p, err := proxy.New(proxy.Config{
		Providers: []proxy.Provider{
			{
				Name:        "google",
				UpstreamURL: upstream.URL,
				PathRewriter: &proxy.VertexAIGooglePathRewriter{
					ProjectID: "azra-dev-prj",
					Region:    "us-central1",
				},
			},
		},
		ProjectID: "azra-dev-prj",
	}, nil, costcalc.New())
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	p.SetUserStore(sqStore)
	p.SetSADefaultBudget(100.0)

	spendCache := taskspend.New(sqStore, taskspend.DefaultTTL)
	taskBudgetAllowlist := auth.NewServiceAccountAllowlist([]string{automationSA})
	tbHandler := taskbudgets.Handler(sqStore, sqStore, taskBudgetAllowlist, spendCache)
	tsHandler := taskspend.Handler(spendCache, sqStore)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/task-budgets", tbHandler)
	mux.HandleFunc("/api/v1/task-budgets/", tbHandler)
	mux.HandleFunc("/api/v1/task-spend/", tsHandler)
	p.RegisterRoutes(mux)

	// Test auth middleware injects the caller identity provided in X-Test-User-Email.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if email := r.Header.Get("X-Test-User-Email"); email != "" {
			r = r.WithContext(auth.NewContext(r.Context(), &auth.Identity{ID: email, Email: email}))
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	// 1. Forwarder SA (allowed to proxy, NOT in taskBudgetAllowlist) cannot create a task budget -> 403.
	createPayload := fmt.Sprintf(`{"task_id":%q,"limit_usd":0.10,"ttl_seconds":3600}`, taskID)
	reqForbid, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/task-budgets", strings.NewReader(createPayload))
	reqForbid.Header.Set("X-Test-User-Email", forwarderSA)
	respForbid, err := http.DefaultClient.Do(reqForbid)
	if err != nil {
		t.Fatalf("forbid POST: %v", err)
	}
	_ = respForbid.Body.Close()
	if respForbid.StatusCode != http.StatusForbidden {
		t.Fatalf("forwarder SA POST status = %d, want 403", respForbid.StatusCode)
	}

	// 2. Automation SA creates the $0.10 task budget -> 201 Created.
	reqCreate, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/task-budgets", strings.NewReader(createPayload))
	reqCreate.Header.Set("X-Test-User-Email", automationSA)
	respCreate, err := http.DefaultClient.Do(reqCreate)
	if err != nil {
		t.Fatalf("create POST: %v", err)
	}
	_ = respCreate.Body.Close()
	if respCreate.StatusCode != http.StatusCreated {
		t.Fatalf("automation SA POST status = %d, want 201", respCreate.StatusCode)
	}

	// Warm spendCache via GET /api/v1/task-spend/{taskID} to verify later invalidation on delete.
	reqSpend, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/task-spend/"+taskID, nil)
	reqSpend.Header.Set("X-Test-User-Email", automationSA)
	respSpend, err := http.DefaultClient.Do(reqSpend)
	if err != nil {
		t.Fatalf("task-spend GET: %v", err)
	}
	_ = respSpend.Body.Close()
	if respSpend.StatusCode != http.StatusOK {
		t.Fatalf("task-spend GET status = %d, want 200", respSpend.StatusCode)
	}

	callProxy := func() (int, string) {
		reqBody := bytes.NewBufferString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/proxy/google/v1beta/models/gemini-2.5-pro:generateContent", reqBody)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-User-Email", forwarderSA)
		req.Header.Set("X-Candela-Job-Id", taskID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("proxy request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		bodyBytes, _ := io.ReadAll(resp.Body)
		var errEnv struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.Unmarshal(bodyBytes, &errEnv)
		return resp.StatusCode, errEnv.Error.Type
	}

	// 3. First proxy call passes ($0.10 remaining) and consumes > $0.10 synchronously.
	if status, errType := callProxy(); status != http.StatusOK {
		t.Fatalf("first proxy call status = %d (%s), want 200", status, errType)
	}

	// 4. Second proxy call is blocked by exhausted task budget -> 402 task_budget_exhausted.
	if status, errType := callProxy(); status != http.StatusPaymentRequired || errType != billing.ReasonTaskBudgetExhausted {
		t.Fatalf("second proxy call = (%d, %q), want (402, %q)", status, errType, billing.ReasonTaskBudgetExhausted)
	}

	// 5. Automation SA deletes the task budget -> 200 OK & invalidates spendCache.
	reqDel, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/v1/task-budgets/"+taskID, nil)
	reqDel.Header.Set("X-Test-User-Email", automationSA)
	respDel, err := http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	_ = respDel.Body.Close()
	if respDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d, want 200", respDel.StatusCode)
	}

	// spendCache must reflect deletion immediately (404, not stale 5s cached entry).
	reqSpendAfter, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/task-spend/"+taskID, nil)
	reqSpendAfter.Header.Set("X-Test-User-Email", automationSA)
	respSpendAfter, err := http.DefaultClient.Do(reqSpendAfter)
	if err != nil {
		t.Fatalf("task-spend GET after delete: %v", err)
	}
	_ = respSpendAfter.Body.Close()
	if respSpendAfter.StatusCode != http.StatusNotFound {
		t.Fatalf("task-spend GET after delete status = %d, want 404 (cache should be invalidated)", respSpendAfter.StatusCode)
	}

	// 6. Third proxy call fails closed with 402 task_budget_missing.
	if status, errType := callProxy(); status != http.StatusPaymentRequired || errType != "task_budget_missing" {
		t.Fatalf("third proxy call = (%d, %q), want (402, %q)", status, errType, "task_budget_missing")
	}
}
