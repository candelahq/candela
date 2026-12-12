package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/candelahq/candela/pkg/auth"
	"github.com/candelahq/candela/pkg/billing"
	"github.com/candelahq/candela/pkg/costcalc"
	candelaotel "github.com/candelahq/candela/pkg/otel"
	"github.com/candelahq/candela/pkg/storage"
)

func TestZeroPHI_DefaultOmitsPromptCompletionReasoning(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-1",
			"model":"gpt-4o",
			"choices":[{"message":{"role":"assistant","content":"<think>secret thought</think>PHI response"}}],
			"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}
		}`))
	}))
	defer upstream.Close()

	submitter := &mockSubmitter{}
	p, err := New(Config{
		Providers:     []Provider{{Name: "openai", UpstreamURL: upstream.URL}},
		ProjectID:     "test-proj",
		MaxContentLen: 0, // Must NOT default to 1000 when IncludeContent=false
	}, submitter, costcalc.New())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	mux := http.NewServeMux()
	p.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/proxy/openai/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"PHI prompt"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	var spans []storage.Span
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		spans = submitter.getSpans()
		if len(spans) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	g := spans[0].GenAI
	if g == nil {
		t.Fatal("GenAI is nil")
	}
	if g.InputContent != "" || g.OutputContent != "" || g.ReasoningContent != "" {
		t.Fatalf("Zero-PHI violated: in=%q out=%q reason=%q", g.InputContent, g.OutputContent, g.ReasoningContent)
	}
}

type failingSAProvisionStore struct {
	budgetUserStore
	setBudgetErr error
}

func (f *failingSAProvisionStore) GetUser(_ context.Context, _ string) (*storage.UserRecord, error) {
	return nil, storage.ErrNotFound
}

func (f *failingSAProvisionStore) CheckBudget(_ context.Context, _ string, est float64) (*storage.BudgetCheckResult, error) {
	return &storage.BudgetCheckResult{
		Allowed:       false,
		Reason:        billing.ReasonNoBudget,
		EstimatedCost: est,
	}, nil
}

func (f *failingSAProvisionStore) SetBudget(_ context.Context, _ *storage.BudgetRecord) error {
	return f.setBudgetErr
}

func TestStrictSABudget_Returns503OnProvisionFailure(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","model":"gpt-4o","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()

	runCase := func(t *testing.T, strict bool, wantStatus int) {
		t.Helper()
		p, err := New(Config{
			Providers:      []Provider{{Name: "openai", UpstreamURL: upstream.URL}},
			ProjectID:      "test-proj",
			StrictSABudget: strict,
		}, &mockSubmitter{}, costcalc.New())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		p.SetUserStore(&failingSAProvisionStore{setBudgetErr: errors.New("db unavailable")})
		p.SetSADefaultBudget(10.0)

		mux := http.NewServeMux()
		p.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodPost, "/proxy/openai/v1/chat/completions",
			strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.NewContext(req.Context(), &auth.User{
			ID:    "worker@proj.iam.gserviceaccount.com",
			Email: "worker@proj.iam.gserviceaccount.com",
		}))

		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Errorf("strict=%v status = %d, want %d (body=%s)", strict, rec.Code, wantStatus, rec.Body.String())
		}
	}

	t.Run("strict_returns_503", func(t *testing.T) {
		runCase(t, true, http.StatusServiceUnavailable)
	})
	t.Run("non_strict_fails_open", func(t *testing.T) {
		runCase(t, false, http.StatusOK)
	})
}

func TestProxyMetrics_WiredIntoProxy(t *testing.T) {
	reg := promclient.NewRegistry()
	exp, err := otelprom.New(otelprom.WithRegisterer(reg))
	if err != nil {
		t.Fatalf("otelprom.New: %v", err)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exp))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	pm, err := candelaotel.NewProxyMetrics(mp)
	if err != nil {
		t.Fatalf("NewProxyMetrics: %v", err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","model":"gpt-4o","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":40}}}`))
	}))
	defer upstream.Close()

	submitter := &mockSubmitter{}
	p, err := New(Config{
		Providers: []Provider{{Name: "openai", UpstreamURL: upstream.URL}},
		ProjectID: "test-proj",
		Metrics:   pm,
	}, submitter, costcalc.New())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	mux := http.NewServeMux()
	p.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/proxy/openai/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()

	// Wait for async span creation to record spans and metrics.
	expectedMetrics := []string{
		"candela_proxy_request_total",
		"candela_proxy_request_active",
		"candela_proxy_tokens_processed_total",
		"candela_proxy_prompt_tokens_total",
		"candela_proxy_cache_read_tokens_total",
		"candela_proxy_cost_usd_USD_total",
	}
	var seen map[string]bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		families, gatherErr := reg.Gather()
		if gatherErr != nil {
			t.Fatalf("reg.Gather: %v", gatherErr)
		}
		seen = make(map[string]bool, len(families))
		for _, f := range families {
			seen[f.GetName()] = true
		}
		allFound := len(submitter.getSpans()) > 0
		if allFound {
			for _, name := range expectedMetrics {
				if !seen[name] {
					allFound = false
					break
				}
			}
		}
		if allFound {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, name := range expectedMetrics {
		if !seen[name] {
			t.Errorf("expected metric %q to be recorded; got %v", name, seen)
		}
	}

	// Verify additive fallback when promptTokens == 0 (input + cache_read + cache_creation).
	p.buildSpan(context.Background(), spanParams{
		provider:     Provider{Name: "anthropic"},
		model:        "claude-sonnet-4",
		inputTokens:  10,
		outputTokens: 5,
		promptTokens: 0,
		cacheTokens:  CacheTokens{CacheReadTokens: 80, CacheCreationTokens: 20},
		startTime:    time.Now().Add(-time.Millisecond),
		endTime:      time.Now(),
	})

	rec := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d", rec.Code)
	}
	metricsBody := rec.Body.String()
	for _, want := range []string{
		`candela_proxy_prompt_tokens_total{model="gpt-4o",otel_scope_name="candela.proxy",otel_scope_schema_url="",otel_scope_version="",provider="openai"} 100`,
		`candela_proxy_cache_read_tokens_total{model="gpt-4o",otel_scope_name="candela.proxy",otel_scope_schema_url="",otel_scope_version="",provider="openai"} 40`,
		`candela_proxy_prompt_tokens_total{model="claude-sonnet-4",otel_scope_name="candela.proxy",otel_scope_schema_url="",otel_scope_version="",provider="anthropic"} 110`,
		`candela_proxy_cache_read_tokens_total{model="claude-sonnet-4",otel_scope_name="candela.proxy",otel_scope_schema_url="",otel_scope_version="",provider="anthropic"} 80`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Errorf("expected /metrics to contain %q\ngot:\n%s", want, metricsBody)
		}
	}
}
