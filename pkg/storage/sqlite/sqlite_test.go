package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(Config{Path: ":memory:"})
	if err != nil {
		t.Fatalf("creating test store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestPing(t *testing.T) {
	s := newTestStore(t)
	if err := s.Ping(context.Background()); err != nil {
		t.Fatalf("ping failed: %v", err)
	}
}

func TestIngestAndGetTrace(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "span-root", TraceID: "trace-1", Name: "agent.run",
			Kind: storage.SpanKindAgent, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(2 * time.Second),
			Duration: 2 * time.Second, ProjectID: "proj-1",
		},
		{
			SpanID: "span-llm", TraceID: "trace-1", ParentSpanID: "span-root",
			Name: "llm.chat", Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(100 * time.Millisecond),
			EndTime:   now.Add(900 * time.Millisecond),
			Duration:  800 * time.Millisecond, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "gemini-2.0-flash", Provider: "google",
				InputTokens: 500, OutputTokens: 200, TotalTokens: 700,
				CostUSD: 0.00013,
			},
		},
		{
			SpanID: "span-tool", TraceID: "trace-1", ParentSpanID: "span-root",
			Name: "tool.search", Kind: storage.SpanKindTool, Status: storage.SpanStatusOK,
			StartTime: now.Add(1 * time.Second),
			EndTime:   now.Add(1500 * time.Millisecond),
			Duration:  500 * time.Millisecond, ProjectID: "proj-1",
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	trace, err := s.GetTrace(ctx, "trace-1")
	if err != nil {
		t.Fatalf("get trace failed: %v", err)
	}

	if trace.TraceID != "trace-1" {
		t.Errorf("trace_id = %s, want trace-1", trace.TraceID)
	}
	if trace.SpanCount != 3 {
		t.Errorf("span_count = %d, want 3", trace.SpanCount)
	}
	if trace.RootSpanName != "agent.run" {
		t.Errorf("root_span_name = %s, want agent.run", trace.RootSpanName)
	}
	if trace.TotalTokens != 700 {
		t.Errorf("total_tokens = %d, want 700", trace.TotalTokens)
	}
	if trace.TotalCostUSD < 0.00012 || trace.TotalCostUSD > 0.00014 {
		t.Errorf("total_cost = %f, want ~0.00013", trace.TotalCostUSD)
	}
}

func TestIngestSpans_CacheTokensRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	span := storage.Span{
		SpanID: "span-cache-1", TraceID: "trace-cache-1", Name: "llm.chat",
		Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
		StartTime: now, EndTime: now.Add(100 * time.Millisecond),
		Duration: 100 * time.Millisecond, ProjectID: "proj-1",
		GenAI: &storage.GenAIAttributes{
			Model: "gemini-2.5-pro", Provider: "google",
			InputTokens: 500, OutputTokens: 200, TotalTokens: 700,
			CostUSD:             0.00013,
			CacheReadTokens:     12500,
			CacheCreationTokens: 3400,
		},
	}

	if err := s.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	// Read back via GetTrace
	trace, err := s.GetTrace(ctx, "trace-cache-1")
	if err != nil {
		t.Fatalf("get trace failed: %v", err)
	}
	if len(trace.Spans) != 1 {
		t.Fatalf("span count = %d, want 1", len(trace.Spans))
	}
	got := trace.Spans[0]
	if got.GenAI == nil {
		t.Fatal("GenAI is nil")
	}
	if got.GenAI.CacheReadTokens != 12500 {
		t.Errorf("GetTrace CacheReadTokens = %d, want 12500", got.GenAI.CacheReadTokens)
	}
	if got.GenAI.CacheCreationTokens != 3400 {
		t.Errorf("GetTrace CacheCreationTokens = %d, want 3400", got.GenAI.CacheCreationTokens)
	}

	// Read back via SearchSpans
	searchRes, err := s.SearchSpans(ctx, storage.SpanQuery{
		StartTime: span.StartTime.Add(-time.Hour),
		EndTime:   span.EndTime.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("search spans: %v", err)
	}
	if len(searchRes.Spans) != 1 {
		t.Fatalf("search span count = %d, want 1", len(searchRes.Spans))
	}
	searchGot := searchRes.Spans[0]
	if searchGot.GenAI == nil {
		t.Fatal("SearchSpans GenAI is nil")
	}
	if searchGot.GenAI.CacheReadTokens != 12500 {
		t.Errorf("SearchSpans CacheReadTokens = %d, want 12500", searchGot.GenAI.CacheReadTokens)
	}
	if searchGot.GenAI.CacheCreationTokens != 3400 {
		t.Errorf("SearchSpans CacheCreationTokens = %d, want 3400", searchGot.GenAI.CacheCreationTokens)
	}

	// Cache-only GenAI span: other GenAI fields remain empty/zero.
	// Verifies that CacheReadTokens / CacheCreationTokens alone trigger
	// reconstruction of GenAIAttributes on round-trip (#527).
	cacheOnlySpan := storage.Span{
		TraceID:   "trace-cache-only",
		SpanID:    "span-cache-only",
		Kind:      storage.SpanKindLLM,
		Status:    storage.SpanStatusOK,
		StartTime: now,
		EndTime:   now.Add(50 * time.Millisecond),
		Duration:  50 * time.Millisecond,
		GenAI: &storage.GenAIAttributes{
			CacheReadTokens:     8000,
			CacheCreationTokens: 1200,
		},
	}

	if err := s.IngestSpans(ctx, []storage.Span{cacheOnlySpan}); err != nil {
		t.Fatalf("ingest cache-only span: %v", err)
	}

	cacheTrace, err := s.GetTrace(ctx, "trace-cache-only")
	if err != nil {
		t.Fatalf("get trace cache-only: %v", err)
	}
	if len(cacheTrace.Spans) != 1 {
		t.Fatalf("span count = %d, want 1", len(cacheTrace.Spans))
	}
	gotCache := cacheTrace.Spans[0]
	if gotCache.GenAI == nil {
		t.Fatal("GenAI is nil for cache-only span in GetTrace")
	}
	if gotCache.GenAI.CacheReadTokens != 8000 {
		t.Errorf("GetTrace cache-only CacheReadTokens = %d, want 8000", gotCache.GenAI.CacheReadTokens)
	}
	if gotCache.GenAI.CacheCreationTokens != 1200 {
		t.Errorf("GetTrace cache-only CacheCreationTokens = %d, want 1200", gotCache.GenAI.CacheCreationTokens)
	}

	cacheSearchRes, err := s.SearchSpans(ctx, storage.SpanQuery{
		StartTime: cacheOnlySpan.StartTime.Add(-time.Hour),
		EndTime:   cacheOnlySpan.EndTime.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("search spans cache-only: %v", err)
	}
	var foundCacheSpan *storage.Span
	for i := range cacheSearchRes.Spans {
		if cacheSearchRes.Spans[i].SpanID == "span-cache-only" {
			foundCacheSpan = &cacheSearchRes.Spans[i]
			break
		}
	}
	if foundCacheSpan == nil {
		t.Fatal("cache-only span not found in SearchSpans")
	}
	if foundCacheSpan.GenAI == nil {
		t.Fatal("GenAI is nil for cache-only span in SearchSpans")
	}
	if foundCacheSpan.GenAI.CacheReadTokens != 8000 {
		t.Errorf("SearchSpans cache-only CacheReadTokens = %d, want 8000", foundCacheSpan.GenAI.CacheReadTokens)
	}
	if foundCacheSpan.GenAI.CacheCreationTokens != 1200 {
		t.Errorf("SearchSpans cache-only CacheCreationTokens = %d, want 1200", foundCacheSpan.GenAI.CacheCreationTokens)
	}
}

func TestGetTraceNotFound(t *testing.T) {
	s := newTestStore(t)
	_, err := s.GetTrace(context.Background(), "nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent trace")
	}
}

func TestGetTrace_UserScoping(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)
	span := storage.Span{
		SpanID: "span-scoped", TraceID: "trace-scoped", Name: "test.span",
		Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
		StartTime: now, EndTime: now.Add(100 * time.Millisecond),
		Duration: 100 * time.Millisecond, ProjectID: "proj-1",
		UserID: "alice",
	}

	if err := s.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	// 1. Matching user scope succeeds
	aliceCtx := storage.WithUserScope(ctx, "alice")
	trace, err := s.GetTrace(aliceCtx, "trace-scoped")
	if err != nil {
		t.Fatalf("expected trace for alice, got error: %v", err)
	}
	if len(trace.Spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(trace.Spans))
	}

	// 2. Unscoped context succeeds (admin / backend query)
	traceUnscoped, err := s.GetTrace(ctx, "trace-scoped")
	if err != nil {
		t.Fatalf("expected trace for unscoped query, got error: %v", err)
	}
	if len(traceUnscoped.Spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(traceUnscoped.Spans))
	}

	// 3. Different user scope returns ErrNotFound (cross-user data isolation)
	bobCtx := storage.WithUserScope(ctx, "bob")
	_, err = s.GetTrace(bobCtx, "trace-scoped")
	if err == nil {
		t.Fatal("expected error for bob accessing alice's trace")
	}
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// 4. Legacy trace with empty UserID is retrievable by scoped caller
	legacySpan := storage.Span{
		SpanID: "span-legacy", TraceID: "trace-legacy", Name: "test.legacy",
		Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
		StartTime: now, EndTime: now.Add(100 * time.Millisecond),
		Duration: 100 * time.Millisecond, ProjectID: "proj-1",
		UserID: "",
	}
	if err := s.IngestSpans(ctx, []storage.Span{legacySpan}); err != nil {
		t.Fatalf("ingest legacy: %v", err)
	}
	traceLegacy, err := s.GetTrace(aliceCtx, "trace-legacy")
	if err != nil {
		t.Fatalf("expected legacy trace to be retrievable by scoped caller, got error: %v", err)
	}
	if len(traceLegacy.Spans) != 1 {
		t.Fatalf("expected 1 span in legacy trace, got %d", len(traceLegacy.Spans))
	}
}

func TestQueryTraces(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Ingest 3 traces.
	for i, name := range []string{"trace-a", "trace-b", "trace-c"} {
		offset := time.Duration(i) * time.Minute
		spans := []storage.Span{
			{
				SpanID: "root-" + name, TraceID: name, Name: "root",
				Kind: storage.SpanKindAgent, Status: storage.SpanStatusOK,
				StartTime: now.Add(offset), EndTime: now.Add(offset + time.Second),
				Duration: time.Second, ProjectID: "proj-1",
			},
			{
				SpanID: "llm-" + name, TraceID: name, ParentSpanID: "root-" + name,
				Name: "llm.chat", Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
				StartTime: now.Add(offset + 100*time.Millisecond),
				EndTime:   now.Add(offset + 500*time.Millisecond),
				Duration:  400 * time.Millisecond, ProjectID: "proj-1",
				GenAI: &storage.GenAIAttributes{
					Model: "gpt-4o", Provider: "openai",
					InputTokens: 100, OutputTokens: 50, TotalTokens: 150,
					CostUSD: 0.0005,
				},
			},
		}
		if err := s.IngestSpans(ctx, spans); err != nil {
			t.Fatalf("ingest failed: %v", err)
		}
	}

	result, err := s.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-time.Hour),
		EndTime:   now.Add(time.Hour),
		PageSize:  10,
	})
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}

	if len(result.Traces) != 3 {
		t.Errorf("got %d traces, want 3", len(result.Traces))
	}

	// Verify each trace has correct aggregates.
	for _, tr := range result.Traces {
		if tr.SpanCount != 2 {
			t.Errorf("trace %s: span_count = %d, want 2", tr.TraceID, tr.SpanCount)
		}
		if tr.LLMCallCount != 1 {
			t.Errorf("trace %s: llm_count = %d, want 1", tr.TraceID, tr.LLMCallCount)
		}
		if tr.TotalTokens != 150 {
			t.Errorf("trace %s: tokens = %d, want 150", tr.TraceID, tr.TotalTokens)
		}
	}
}

func TestGetUsageSummary(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "t1", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(time.Second), Duration: time.Second,
			ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "gpt-4o", Provider: "openai",
				InputTokens: 1000, OutputTokens: 500, TotalTokens: 1500,
				CostUSD: 0.0075,
			},
		},
		{
			SpanID: "s2", TraceID: "t1", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusError,
			StartTime: now.Add(time.Second), EndTime: now.Add(2 * time.Second),
			Duration: time.Second, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "gpt-4o", Provider: "openai",
				InputTokens: 200, OutputTokens: 0, TotalTokens: 200,
				CostUSD: 0.0005,
			},
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	summary, err := s.GetUsageSummary(ctx, storage.UsageQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-time.Hour),
		EndTime:   now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("usage summary failed: %v", err)
	}

	if summary.TotalTraces != 1 {
		t.Errorf("total_traces = %d, want 1", summary.TotalTraces)
	}
	if summary.TotalSpans != 2 {
		t.Errorf("total_spans = %d, want 2", summary.TotalSpans)
	}
	if summary.TotalLLMCalls != 2 {
		t.Errorf("total_llm_calls = %d, want 2", summary.TotalLLMCalls)
	}
	if summary.TotalInputTokens != 1200 {
		t.Errorf("total_input_tokens = %d, want 1200", summary.TotalInputTokens)
	}
	// Both spans belong to trace t1. Since t1 contains an errored span,
	// the trace-level error rate is 1.0 (1 errored trace / 1 total trace).
	if summary.ErrorRate < 0.9 || summary.ErrorRate > 1.1 {
		t.Errorf("error_rate = %f, want ~1.0 (trace-level)", summary.ErrorRate)
	}
}

func TestGetModelBreakdown(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "t1", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(time.Second), Duration: time.Second,
			ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "gpt-4o", Provider: "openai",
				InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CostUSD: 0.01,
			},
		},
		{
			SpanID: "s2", TraceID: "t1", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(time.Second), Duration: time.Second,
			ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "gemini-2.0-flash", Provider: "google",
				InputTokens: 200, OutputTokens: 100, TotalTokens: 300, CostUSD: 0.001,
			},
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	models, err := s.GetModelBreakdown(ctx, storage.UsageQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-time.Hour),
		EndTime:   now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("model breakdown failed: %v", err)
	}

	if len(models) != 2 {
		t.Fatalf("got %d models, want 2", len(models))
	}

	// Sorted by cost DESC, so gpt-4o first.
	if models[0].Model != "gpt-4o" {
		t.Errorf("first model = %s, want gpt-4o", models[0].Model)
	}
	if models[1].Model != "gemini-2.0-flash" {
		t.Errorf("second model = %s, want gemini-2.0-flash", models[1].Model)
	}
}

func TestSearchSpans(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "t1", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(time.Second), Duration: time.Second,
			ProjectID: "proj-1",
			GenAI:     &storage.GenAIAttributes{Model: "gpt-4o", Provider: "openai"},
		},
		{
			SpanID: "s2", TraceID: "t1", Name: "tool.search",
			Kind: storage.SpanKindTool, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(time.Second), Duration: time.Second,
			ProjectID: "proj-1",
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	// Search by kind.
	result, err := s.SearchSpans(ctx, storage.SpanQuery{
		ProjectID: "proj-1",
		Kind:      storage.SpanKindLLM,
		StartTime: now.Add(-time.Hour),
		EndTime:   now.Add(time.Hour),
		PageSize:  10,
	})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(result.Spans) != 1 {
		t.Errorf("got %d spans, want 1 (LLM only)", len(result.Spans))
	}
}
func TestGetTenantLeaderboard(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "t1", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(time.Second), Duration: time.Second,
			ProjectID: "proj-1", TenantID: "tenant-a",
			GenAI: &storage.GenAIAttributes{
				Model: "gpt-4o", Provider: "openai",
				InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CostUSD: 0.01,
			},
		},
		{
			SpanID: "s2", TraceID: "t1", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(time.Second), Duration: time.Second,
			ProjectID: "proj-1", TenantID: "tenant-a",
			GenAI: &storage.GenAIAttributes{
				Model: "gpt-4o", Provider: "openai",
				InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CostUSD: 0.01,
			},
		},
		{
			SpanID: "s3", TraceID: "t2", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(time.Second), Duration: time.Second,
			ProjectID: "proj-1", TenantID: "tenant-b",
			GenAI: &storage.GenAIAttributes{
				Model: "claude-3-opus", Provider: "anthropic",
				InputTokens: 200, OutputTokens: 100, TotalTokens: 300, CostUSD: 0.05,
			},
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	leaderboard, err := s.GetTenantLeaderboard(ctx, storage.UsageQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-time.Hour),
		EndTime:   now.Add(time.Hour),
	}, 10)
	if err != nil {
		t.Fatalf("leaderboard failed: %v", err)
	}

	if len(leaderboard) != 2 {
		t.Fatalf("got %d tenants, want 2", len(leaderboard))
	}

	// tenant-b should be first (cost 0.05 vs 0.02).
	if leaderboard[0].TenantID != "tenant-b" {
		t.Errorf("first tenant = %s, want tenant-b", leaderboard[0].TenantID)
	}
	if leaderboard[0].CostUSD != 0.05 {
		t.Errorf("tenant-b cost = %f, want 0.05", leaderboard[0].CostUSD)
	}
	if leaderboard[0].TopModel != "claude-3-opus" {
		t.Errorf("tenant-b top_model = %q, want claude-3-opus", leaderboard[0].TopModel)
	}

	if leaderboard[1].TenantID != "tenant-a" {
		t.Errorf("second tenant = %s, want tenant-a", leaderboard[1].TenantID)
	}
	// tenant-a has 2 spans but both belong to trace t1, so CallCount = 1 distinct trace.
	if leaderboard[1].CallCount != 1 {
		t.Errorf("tenant-a calls = %d, want 1 (distinct traces)", leaderboard[1].CallCount)
	}
	if leaderboard[1].CostUSD != 0.02 {
		t.Errorf("tenant-a cost = %f, want 0.02", leaderboard[1].CostUSD)
	}
}

func TestQueryFilter_Model_SQLite(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "trace-gpt", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-2 * time.Second), EndTime: now.Add(-1 * time.Second),
			Duration: time.Second, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "gpt-4o", Provider: "openai",
				InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CostUSD: 0.001,
			},
		},
		{
			SpanID: "s2", TraceID: "trace-gem", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-1 * time.Second), EndTime: now,
			Duration: time.Second, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "gemini-2.0", Provider: "google",
				InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CostUSD: 0.001,
			},
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := s.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
		PageSize:  10,
		Model:     "gpt-4o",
	})
	if err != nil {
		t.Fatalf("query traces: %v", err)
	}

	if len(result.Traces) != 1 {
		t.Fatalf("trace count = %d, want 1", len(result.Traces))
	}
	if result.Traces[0].TraceID != "trace-gpt" {
		t.Errorf("trace_id = %q, want trace-gpt", result.Traces[0].TraceID)
	}
}

func TestQueryFilter_Provider_SQLite(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "trace-oai", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-2 * time.Second), EndTime: now.Add(-1 * time.Second),
			Duration: time.Second, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "gpt-4o", Provider: "openai",
				InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CostUSD: 0.001,
			},
		},
		{
			SpanID: "s2", TraceID: "trace-goog", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-1 * time.Second), EndTime: now,
			Duration: time.Second, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "gemini-2.0", Provider: "google",
				InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CostUSD: 0.001,
			},
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := s.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
		PageSize:  10,
		Provider:  "openai",
	})
	if err != nil {
		t.Fatalf("query traces: %v", err)
	}

	if len(result.Traces) != 1 {
		t.Fatalf("trace count = %d, want 1", len(result.Traces))
	}
	if result.Traces[0].TraceID != "trace-oai" {
		t.Errorf("trace_id = %q, want trace-oai", result.Traces[0].TraceID)
	}
}

func TestQueryFilter_Search_SQLite(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "trace-chat", Name: "llm.chat.completion",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-2 * time.Second), EndTime: now.Add(-1 * time.Second),
			Duration: time.Second, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{Model: "gpt-4o", Provider: "openai", CostUSD: 0.001},
		},
		{
			SpanID: "s2", TraceID: "trace-search", Name: "tool.search",
			Kind: storage.SpanKindTool, Status: storage.SpanStatusOK,
			StartTime: now.Add(-1 * time.Second), EndTime: now,
			Duration: time.Second, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{Model: "gpt-4o", Provider: "openai", CostUSD: 0.001},
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := s.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
		PageSize:  10,
		Search:    "chat",
	})
	if err != nil {
		t.Fatalf("query traces: %v", err)
	}

	if len(result.Traces) != 1 {
		t.Fatalf("trace count = %d, want 1", len(result.Traces))
	}
	if result.Traces[0].TraceID != "trace-chat" {
		t.Errorf("trace_id = %q, want trace-chat", result.Traces[0].TraceID)
	}
}

func TestQueryFilter_StatusOK_SQLite(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// trace-ok: all spans OK
	spans := []storage.Span{
		{
			SpanID: "s-ok", TraceID: "trace-ok", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-3 * time.Second), EndTime: now.Add(-2 * time.Second),
			Duration: time.Second, ProjectID: "proj-1",
		},
		// trace-err: has an error span
		{
			SpanID: "s-err", TraceID: "trace-err", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusError,
			StartTime: now.Add(-1 * time.Second), EndTime: now,
			Duration: time.Second, ProjectID: "proj-1",
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := s.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
		PageSize:  10,
		Status:    storage.SpanStatusOK,
	})
	if err != nil {
		t.Fatalf("query traces: %v", err)
	}

	if len(result.Traces) != 1 {
		t.Fatalf("trace count = %d, want 1 (only OK traces)", len(result.Traces))
	}
	if result.Traces[0].TraceID != "trace-ok" {
		t.Errorf("trace_id = %q, want trace-ok", result.Traces[0].TraceID)
	}
}

func TestQueryFilter_StatusError_SQLite(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		// trace-ok: all spans OK
		{
			SpanID: "s-ok", TraceID: "trace-ok", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-3 * time.Second), EndTime: now.Add(-2 * time.Second),
			Duration: time.Second, ProjectID: "proj-1",
		},
		// trace-err: has an error span
		{
			SpanID: "s-err", TraceID: "trace-err", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusError,
			StartTime: now.Add(-1 * time.Second), EndTime: now,
			Duration: time.Second, ProjectID: "proj-1",
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := s.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
		PageSize:  10,
		Status:    storage.SpanStatusError,
	})
	if err != nil {
		t.Fatalf("query traces: %v", err)
	}

	if len(result.Traces) != 1 {
		t.Fatalf("trace count = %d, want 1 (only error traces)", len(result.Traces))
	}
	if result.Traces[0].TraceID != "trace-err" {
		t.Errorf("trace_id = %q, want trace-err", result.Traces[0].TraceID)
	}
}

func TestQueryFilter_JobID_SQLite(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "trace-job1", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-2 * time.Second), EndTime: now.Add(-1 * time.Second),
			Duration: time.Second, ProjectID: "proj-1", JobID: "experiment-alpha",
			GenAI: &storage.GenAIAttributes{
				Model: "gpt-4o", Provider: "openai",
				InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CostUSD: 0.001,
			},
		},
		{
			SpanID: "s2", TraceID: "trace-job2", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-1 * time.Second), EndTime: now,
			Duration: time.Second, ProjectID: "proj-1", JobID: "experiment-beta",
			GenAI: &storage.GenAIAttributes{
				Model: "gpt-4o", Provider: "openai",
				InputTokens: 100, OutputTokens: 50, TotalTokens: 150, CostUSD: 0.001,
			},
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := s.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
		PageSize:  10,
		JobID:     "experiment-alpha",
	})
	if err != nil {
		t.Fatalf("query traces: %v", err)
	}

	if len(result.Traces) != 1 {
		t.Fatalf("trace count = %d, want 1", len(result.Traces))
	}
	if result.Traces[0].TraceID != "trace-job1" {
		t.Errorf("trace_id = %q, want trace-job1", result.Traces[0].TraceID)
	}
}

func TestQueryTraces_AllFiltersSimultaneously_SQLite(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	createSpan := func(id, traceID, project, user, tenant, env, model, provider, name, jobID string, status storage.SpanStatus, tOffset time.Duration) storage.Span {
		startTime := now.Add(tOffset)
		return storage.Span{
			SpanID:      id,
			TraceID:     traceID,
			Name:        name,
			Kind:        storage.SpanKindLLM,
			Status:      status,
			StartTime:   startTime,
			EndTime:     startTime.Add(50 * time.Millisecond),
			Duration:    50 * time.Millisecond,
			ProjectID:   project,
			UserID:      user,
			TenantID:    tenant,
			Environment: env,
			JobID:       jobID,
			GenAI: &storage.GenAIAttributes{
				Model:        model,
				Provider:     provider,
				InputTokens:  100,
				OutputTokens: 50,
				TotalTokens:  150,
				CostUSD:      0.001,
			},
		}
	}

	sTarget := createSpan("s-target", "trace-target", "proj-alpha", "alice@example.com", "tenant-corp", "prod", "gpt-4o", "openai", "rag.query.search", "job-42", storage.SpanStatusError, 0)

	spans := []storage.Span{
		sTarget,
		createSpan("s2", "trace-diff-proj", "proj-other", "alice@example.com", "tenant-corp", "prod", "gpt-4o", "openai", "rag.query.search", "job-42", storage.SpanStatusError, 0),
		createSpan("s3", "trace-diff-user", "proj-alpha", "bob@example.com", "tenant-corp", "prod", "gpt-4o", "openai", "rag.query.search", "job-42", storage.SpanStatusError, 0),
		createSpan("s4", "trace-diff-tenant", "proj-alpha", "alice@example.com", "tenant-other", "prod", "gpt-4o", "openai", "rag.query.search", "job-42", storage.SpanStatusError, 0),
		createSpan("s5", "trace-diff-env", "proj-alpha", "alice@example.com", "tenant-corp", "staging", "gpt-4o", "openai", "rag.query.search", "job-42", storage.SpanStatusError, 0),
		createSpan("s6", "trace-diff-model", "proj-alpha", "alice@example.com", "tenant-corp", "prod", "claude-3-5-sonnet", "openai", "rag.query.search", "job-42", storage.SpanStatusError, 0),
		createSpan("s7", "trace-diff-provider", "proj-alpha", "alice@example.com", "tenant-corp", "prod", "gpt-4o", "azure", "rag.query.search", "job-42", storage.SpanStatusError, 0),
		createSpan("s8", "trace-diff-search", "proj-alpha", "alice@example.com", "tenant-corp", "prod", "gpt-4o", "openai", "embeddings.generate", "job-42", storage.SpanStatusError, 0),
		createSpan("s9", "trace-diff-job", "proj-alpha", "alice@example.com", "tenant-corp", "prod", "gpt-4o", "openai", "rag.query.search", "job-99", storage.SpanStatusError, 0),
		createSpan("s10", "trace-diff-status", "proj-alpha", "alice@example.com", "tenant-corp", "prod", "gpt-4o", "openai", "rag.query.search", "job-42", storage.SpanStatusOK, 0),
		createSpan("s11", "trace-diff-time", "proj-alpha", "alice@example.com", "tenant-corp", "prod", "gpt-4o", "openai", "rag.query.search", "job-42", storage.SpanStatusError, -24*time.Hour),
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	res, err := s.QueryTraces(ctx, storage.TraceQuery{
		ProjectID:   "proj-alpha",
		StartTime:   now.Add(-time.Hour),
		EndTime:     now.Add(time.Hour),
		UserID:      "alice@example.com",
		TenantID:    "tenant-corp",
		Environment: "prod",
		Model:       "gpt-4o",
		Provider:    "openai",
		Search:      "query",
		JobID:       "job-42",
		Status:      storage.SpanStatusError,
		PageSize:    10,
	})
	if err != nil {
		t.Fatalf("query with all filters failed: %v", err)
	}

	if len(res.Traces) != 1 {
		t.Fatalf("got %d traces, want exactly 1", len(res.Traces))
	}
	if res.Traces[0].TraceID != "trace-target" {
		t.Errorf("got trace %s, want trace-target", res.Traces[0].TraceID)
	}
}

// TestPromptTokensAndCacheCostRoundTrip proves the true prompt size and the
// cache dollars survive storage and aggregate, which is what the local traces
// API and the usage views read.
func TestPromptTokensAndCacheCostRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "span-cost-1", TraceID: "trace-cost-1", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(100 * time.Millisecond),
			Duration: 100 * time.Millisecond, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "claude-sonnet-4-20250514", Provider: "anthropic",
				InputTokens: 121, OutputTokens: 12, TotalTokens: 133,
				CostUSD: 0.000543, PromptTokens: 190,
				CacheReadTokens: 80, CacheCreationTokens: 10,
				CacheCostUSD:   6.15e-5,
				ThinkingTokens: 7,
			},
		},
		{
			SpanID: "span-cost-2", TraceID: "trace-cost-2", Name: "llm.chat",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(time.Second), EndTime: now.Add(time.Second + 100*time.Millisecond),
			Duration: 100 * time.Millisecond, ProjectID: "proj-1",
			GenAI: &storage.GenAIAttributes{
				Model: "claude-sonnet-4-20250514", Provider: "anthropic",
				InputTokens: 100, OutputTokens: 8, TotalTokens: 108,
				CostUSD: 0.00042, PromptTokens: 100,
			},
		},
	}

	if err := s.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	trace, err := s.GetTrace(ctx, "trace-cost-1")
	if err != nil {
		t.Fatalf("get trace failed: %v", err)
	}
	if got := trace.Spans[0].GenAI; got == nil {
		t.Fatal("GenAI is nil")
	} else {
		if got.PromptTokens != 190 {
			t.Errorf("GetTrace PromptTokens = %d, want 190", got.PromptTokens)
		}
		if diff := got.CacheCostUSD - 6.15e-5; diff > 1e-12 || diff < -1e-12 {
			t.Errorf("GetTrace CacheCostUSD = %g, want 6.15e-05", got.CacheCostUSD)
		}
		if got.ThinkingTokens != 7 {
			t.Errorf("GetTrace ThinkingTokens = %d, want 7", got.ThinkingTokens)
		}
	}

	search, err := s.SearchSpans(ctx, storage.SpanQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-time.Hour),
		EndTime:   now.Add(time.Hour),
		Kind:      storage.SpanKindLLM,
	})
	if err != nil {
		t.Fatalf("search spans failed: %v", err)
	}
	if len(search.Spans) != 2 {
		t.Fatalf("SearchSpans returned %d spans, want 2", len(search.Spans))
	}
	if got := search.Spans[0].GenAI; got == nil || got.PromptTokens != 100 {
		t.Errorf("SearchSpans PromptTokens = %v, want 100", got)
	}

	query := storage.UsageQuery{
		ProjectID: "proj-1",
		StartTime: now.Add(-time.Hour),
		EndTime:   now.Add(time.Hour),
	}
	summary, err := s.GetUsageSummary(ctx, query)
	if err != nil {
		t.Fatalf("usage summary failed: %v", err)
	}
	if summary.TotalPromptTokens != 290 {
		t.Errorf("TotalPromptTokens = %d, want 290", summary.TotalPromptTokens)
	}
	if diff := summary.TotalCacheCostUSD - 6.15e-5; diff > 1e-12 || diff < -1e-12 {
		t.Errorf("TotalCacheCostUSD = %g, want 6.15e-05", summary.TotalCacheCostUSD)
	}

	models, err := s.GetModelBreakdown(ctx, query)
	if err != nil {
		t.Fatalf("model breakdown failed: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("GetModelBreakdown returned %d models, want 1", len(models))
	}
	if models[0].PromptTokens != 290 {
		t.Errorf("model PromptTokens = %d, want 290", models[0].PromptTokens)
	}
	if diff := models[0].CacheCostUSD - 6.15e-5; diff > 1e-12 || diff < -1e-12 {
		t.Errorf("model CacheCostUSD = %g, want 6.15e-05", models[0].CacheCostUSD)
	}
}

func TestNewFileStoreRestrictsPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support POSIX permission bits")
	}
	path := filepath.Join(t.TempDir(), "spans.db")
	s, err := New(Config{Path: path})
	if err != nil {
		t.Fatalf("creating file store: %v", err)
	}
	defer func() { _ = s.Close() }()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat db file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("db file permissions = %o, want 600", got)
	}
}
