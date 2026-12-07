package duckdb

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"

	"github.com/candelahq/candela/pkg/storage"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	// Use a unique in-memory database per test.
	// DuckDB treats empty string as default file; use ":memory:" for true in-memory.
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatalf("opening duckdb: %v", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		t.Fatalf("migrating: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testSpan(id, traceID string, kind storage.SpanKind, model string) storage.Span {
	now := time.Now().UTC().Truncate(time.Microsecond) // DuckDB TIMESTAMP is microsecond precision
	return storage.Span{
		SpanID:       id,
		TraceID:      traceID,
		ParentSpanID: "",
		Name:         "test." + id,
		Kind:         kind,
		Status:       storage.SpanStatusOK,
		StartTime:    now,
		EndTime:      now.Add(100 * time.Millisecond),
		Duration:     100 * time.Millisecond,
		ProjectID:    "proj-test",
		Environment:  "test",
		ServiceName:  "candela-test",
		GenAI: &storage.GenAIAttributes{
			Model:        model,
			Provider:     "openai",
			InputTokens:  100,
			OutputTokens: 50,
			TotalTokens:  150,
			CostUSD:      0.001,
		},
		Attributes: map[string]string{
			"env":     "test",
			"version": "1.0",
		},
	}
}

func TestNew_InMemory(t *testing.T) {
	store := newTestStore(t)
	if err := store.Ping(context.Background()); err != nil {
		t.Fatalf("ping failed: %v", err)
	}
}

func TestNew_MaxOpenConns(t *testing.T) {
	store, err := New(Config{Path: t.TempDir() + "/candela.duckdb"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = store.Close() }()

	stats := store.db.Stats()
	if stats.MaxOpenConnections != 1 {
		t.Errorf("expected MaxOpenConnections 1, got %d", stats.MaxOpenConnections)
	}
}

func TestIngestSpans_RoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	span := testSpan("span-1", "trace-1", storage.SpanKindLLM, "gpt-4o")

	// Ingest
	if err := store.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	// Read back
	trace, err := store.GetTrace(ctx, "trace-1")
	if err != nil {
		t.Fatalf("get trace: %v", err)
	}

	if len(trace.Spans) != 1 {
		t.Fatalf("span count = %d, want 1", len(trace.Spans))
	}

	got := trace.Spans[0]
	if got.SpanID != "span-1" {
		t.Errorf("SpanID = %q, want %q", got.SpanID, "span-1")
	}
	if got.TraceID != "trace-1" {
		t.Errorf("TraceID = %q, want %q", got.TraceID, "trace-1")
	}
	if got.Kind != storage.SpanKindLLM {
		t.Errorf("Kind = %d, want %d", got.Kind, storage.SpanKindLLM)
	}
	if got.GenAI == nil {
		t.Fatal("GenAI is nil")
	}
	if got.GenAI.Model != "gpt-4o" {
		t.Errorf("Model = %q, want %q", got.GenAI.Model, "gpt-4o")
	}
	if got.GenAI.TotalTokens != 150 {
		t.Errorf("TotalTokens = %d, want 150", got.GenAI.TotalTokens)
	}
}

func TestIngestSpans_CacheTokensRoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	span := testSpan("span-cache-1", "trace-cache-1", storage.SpanKindLLM, "gemini-2.5-pro")
	span.GenAI.CacheReadTokens = 12500
	span.GenAI.CacheCreationTokens = 3400
	span.GenAI.PromptTokens = 20000
	span.GenAI.CacheCostUSD = 0.00125
	span.GenAI.ThinkingTokens = 450

	if err := store.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	// Read back via GetTrace
	trace, err := store.GetTrace(ctx, "trace-cache-1")
	if err != nil {
		t.Fatalf("get trace: %v", err)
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
	if got.GenAI.PromptTokens != 20000 {
		t.Errorf("GetTrace PromptTokens = %d, want 20000", got.GenAI.PromptTokens)
	}
	if got.GenAI.CacheCostUSD != 0.00125 {
		t.Errorf("GetTrace CacheCostUSD = %g, want 0.00125", got.GenAI.CacheCostUSD)
	}
	if got.GenAI.ThinkingTokens != 450 {
		t.Errorf("GetTrace ThinkingTokens = %d, want 450", got.GenAI.ThinkingTokens)
	}

	// Read back via SearchSpans
	searchRes, err := store.SearchSpans(ctx, storage.SpanQuery{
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
	now := time.Now().UTC()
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

	if err := store.IngestSpans(ctx, []storage.Span{cacheOnlySpan}); err != nil {
		t.Fatalf("ingest cache-only span: %v", err)
	}

	cacheTrace, err := store.GetTrace(ctx, "trace-cache-only")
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

	cacheSearchRes, err := store.SearchSpans(ctx, storage.SpanQuery{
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

func TestIngestSpans_Attributes(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	span := testSpan("span-attr", "trace-attr", storage.SpanKindLLM, "gemini-2.0")
	span.Attributes = map[string]string{
		"deployment.region": "us-central1",
		"user.tier":         "premium",
	}

	if err := store.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	trace, err := store.GetTrace(ctx, "trace-attr")
	if err != nil {
		t.Fatalf("get trace: %v", err)
	}

	got := trace.Spans[0]
	if len(got.Attributes) != 2 {
		t.Fatalf("attributes count = %d, want 2", len(got.Attributes))
	}
	if got.Attributes["deployment.region"] != "us-central1" {
		t.Errorf("Attributes[deployment.region] = %q, want %q", got.Attributes["deployment.region"], "us-central1")
	}
	if got.Attributes["user.tier"] != "premium" {
		t.Errorf("Attributes[user.tier] = %q, want %q", got.Attributes["user.tier"], "premium")
	}
}

func TestGetTrace_UserScoping(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	span := testSpan("span-scoped", "trace-scoped", storage.SpanKindLLM, "gpt-4o")
	span.UserID = "alice"

	if err := store.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	// 1. Matching user scope succeeds
	aliceCtx := storage.WithUserScope(ctx, "alice")
	trace, err := store.GetTrace(aliceCtx, "trace-scoped")
	if err != nil {
		t.Fatalf("expected trace for alice, got error: %v", err)
	}
	if len(trace.Spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(trace.Spans))
	}

	// 2. Unscoped context succeeds (admin / backend query)
	traceUnscoped, err := store.GetTrace(ctx, "trace-scoped")
	if err != nil {
		t.Fatalf("expected trace for unscoped query, got error: %v", err)
	}
	if len(traceUnscoped.Spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(traceUnscoped.Spans))
	}

	// 3. Different user scope returns ErrNotFound (cross-user data isolation)
	bobCtx := storage.WithUserScope(ctx, "bob")
	_, err = store.GetTrace(bobCtx, "trace-scoped")
	if err == nil {
		t.Fatal("expected error for bob accessing alice's trace")
	}
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// 4. Legacy trace with empty UserID is retrievable by scoped caller
	legacySpan := testSpan("span-legacy", "trace-legacy", storage.SpanKindLLM, "gpt-4o")
	legacySpan.UserID = ""
	if err := store.IngestSpans(ctx, []storage.Span{legacySpan}); err != nil {
		t.Fatalf("ingest legacy: %v", err)
	}
	traceLegacy, err := store.GetTrace(aliceCtx, "trace-legacy")
	if err != nil {
		t.Fatalf("expected legacy trace to be retrievable by scoped caller, got error: %v", err)
	}
	if len(traceLegacy.Spans) != 1 {
		t.Fatalf("expected 1 span in legacy trace, got %d", len(traceLegacy.Spans))
	}
}

func TestIngestSpans_NilGenAI(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	span := storage.Span{
		SpanID:    "span-noai",
		TraceID:   "trace-noai",
		Name:      "http.request",
		Kind:      storage.SpanKindGeneral,
		Status:    storage.SpanStatusOK,
		StartTime: time.Now().UTC().Truncate(time.Microsecond),
		EndTime:   time.Now().UTC().Add(50 * time.Millisecond).Truncate(time.Microsecond),
		Duration:  50 * time.Millisecond,
		ProjectID: "proj-test",
	}

	if err := store.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	trace, err := store.GetTrace(ctx, "trace-noai")
	if err != nil {
		t.Fatalf("get trace: %v", err)
	}
	if trace.Spans[0].GenAI != nil {
		t.Error("GenAI should be nil for non-LLM span")
	}
}

func TestGetTrace_NotFound(t *testing.T) {
	store := newTestStore(t)
	_, err := store.GetTrace(context.Background(), "nonexistent")
	if err == nil {
		t.Fatal("expected error for missing trace")
	}
}

func TestQueryTraces(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		testSpan("s1", "trace-a", storage.SpanKindLLM, "gpt-4o"),
		testSpan("s2", "trace-b", storage.SpanKindLLM, "gemini-2.0"),
	}
	// Spread them in time so ordering is deterministic.
	spans[0].StartTime = now.Add(-2 * time.Second)
	spans[0].EndTime = now.Add(-1 * time.Second)
	spans[1].StartTime = now.Add(-1 * time.Second)
	spans[1].EndTime = now

	if err := store.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := store.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-test",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
		PageSize:  10,
	})
	if err != nil {
		t.Fatalf("query traces: %v", err)
	}

	if len(result.Traces) != 2 {
		t.Fatalf("trace count = %d, want 2", len(result.Traces))
	}
	// Most recent first.
	if result.Traces[0].TraceID != "trace-b" {
		t.Errorf("first trace = %q, want trace-b (most recent)", result.Traces[0].TraceID)
	}
}

func TestSearchSpans_FilterByKind(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		testSpan("llm-1", "trace-mix", storage.SpanKindLLM, "gpt-4o"),
		{
			SpanID: "tool-1", TraceID: "trace-mix", Name: "search",
			Kind: storage.SpanKindTool, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(50 * time.Millisecond),
			Duration: 50 * time.Millisecond, ProjectID: "proj-test",
		},
	}

	if err := store.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := store.SearchSpans(ctx, storage.SpanQuery{
		ProjectID: "proj-test",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
		Kind:      storage.SpanKindLLM,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}

	if len(result.Spans) != 1 {
		t.Fatalf("span count = %d, want 1 (only LLM)", len(result.Spans))
	}
	if result.Spans[0].SpanID != "llm-1" {
		t.Errorf("SpanID = %q, want llm-1", result.Spans[0].SpanID)
	}
}

func TestGetUsageSummary(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		testSpan("s1", "trace-u1", storage.SpanKindLLM, "gpt-4o"),
		testSpan("s2", "trace-u2", storage.SpanKindLLM, "gpt-4o"),
	}
	spans[0].StartTime = now
	spans[0].EndTime = now.Add(100 * time.Millisecond)
	spans[1].StartTime = now
	spans[1].EndTime = now.Add(200 * time.Millisecond)

	if err := store.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	summary, err := store.GetUsageSummary(ctx, storage.UsageQuery{
		ProjectID: "proj-test",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
	})
	if err != nil {
		t.Fatalf("usage: %v", err)
	}

	if summary.TotalTraces != 2 {
		t.Errorf("TotalTraces = %d, want 2", summary.TotalTraces)
	}
	if summary.TotalSpans != 2 {
		t.Errorf("TotalSpans = %d, want 2", summary.TotalSpans)
	}
	if summary.TotalLLMCalls != 2 {
		t.Errorf("TotalLLMCalls = %d, want 2", summary.TotalLLMCalls)
	}
	// Each span has 100 input tokens.
	if summary.TotalInputTokens != 200 {
		t.Errorf("TotalInputTokens = %d, want 200", summary.TotalInputTokens)
	}
}

func TestGetModelBreakdown(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		testSpan("s1", "t1", storage.SpanKindLLM, "gpt-4o"),
		testSpan("s2", "t2", storage.SpanKindLLM, "gpt-4o"),
		testSpan("s3", "t3", storage.SpanKindLLM, "gemini-2.0"),
	}
	for i := range spans {
		spans[i].StartTime = now
		spans[i].EndTime = now.Add(100 * time.Millisecond)
	}

	if err := store.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	models, err := store.GetModelBreakdown(ctx, storage.UsageQuery{
		ProjectID: "proj-test",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
	})
	if err != nil {
		t.Fatalf("model breakdown: %v", err)
	}

	if len(models) != 2 {
		t.Fatalf("model count = %d, want 2", len(models))
	}

	// Both models have same cost per call, but gpt-4o has 2 calls.
	byModel := make(map[string]storage.ModelUsage)
	for _, m := range models {
		byModel[m.Model] = m
	}
	if byModel["gpt-4o"].CallCount != 2 {
		t.Errorf("gpt-4o calls = %d, want 2", byModel["gpt-4o"].CallCount)
	}
	if byModel["gemini-2.0"].CallCount != 1 {
		t.Errorf("gemini-2.0 calls = %d, want 1", byModel["gemini-2.0"].CallCount)
	}
}

func TestIngestSpans_EmptyBatch(t *testing.T) {
	store := newTestStore(t)
	// Should not error on empty input.
	if err := store.IngestSpans(context.Background(), nil); err != nil {
		t.Fatalf("ingest empty: %v", err)
	}
	if err := store.IngestSpans(context.Background(), []storage.Span{}); err != nil {
		t.Fatalf("ingest empty slice: %v", err)
	}
}

func TestBuildTrace_Aggregation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "root", TraceID: "t1", Name: "agent.run",
			Kind: storage.SpanKindAgent, StartTime: now, EndTime: now.Add(2 * time.Second),
			ProjectID: "p1", Environment: "prod",
		},
		{
			SpanID: "llm-1", TraceID: "t1", ParentSpanID: "root", Name: "llm.chat",
			Kind: storage.SpanKindLLM, StartTime: now.Add(100 * time.Millisecond), EndTime: now.Add(500 * time.Millisecond),
			ProjectID: "p1",
			GenAI:     &storage.GenAIAttributes{TotalTokens: 1000, CostUSD: 0.01},
		},
		{
			SpanID: "llm-2", TraceID: "t1", ParentSpanID: "root", Name: "llm.chat",
			Kind: storage.SpanKindLLM, StartTime: now.Add(1 * time.Second), EndTime: now.Add(1500 * time.Millisecond),
			ProjectID: "p1",
			GenAI:     &storage.GenAIAttributes{TotalTokens: 2000, CostUSD: 0.02},
		},
	}

	trace := buildTrace("t1", spans)

	if trace.RootSpanName != "agent.run" {
		t.Errorf("RootSpanName = %q, want agent.run", trace.RootSpanName)
	}
	if trace.TotalTokens != 3000 {
		t.Errorf("TotalTokens = %d, want 3000", trace.TotalTokens)
	}
	if trace.TotalCostUSD < 0.029 || trace.TotalCostUSD > 0.031 {
		t.Errorf("TotalCostUSD = %f, want ~0.03", trace.TotalCostUSD)
	}
	if trace.SpanCount != 3 {
		t.Errorf("SpanCount = %d, want 3", trace.SpanCount)
	}
	if trace.Duration != 2*time.Second {
		t.Errorf("Duration = %v, want 2s", trace.Duration)
	}
}

func TestIngestSpans_EmptyAttributes(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	span := storage.Span{
		SpanID:     "span-empty-attrs",
		TraceID:    "trace-empty-attrs",
		Name:       "test.empty",
		Kind:       storage.SpanKindLLM,
		Status:     storage.SpanStatusOK,
		StartTime:  time.Now().UTC().Truncate(time.Microsecond),
		EndTime:    time.Now().UTC().Add(50 * time.Millisecond).Truncate(time.Microsecond),
		Duration:   50 * time.Millisecond,
		ProjectID:  "proj-test",
		Attributes: map[string]string{}, // empty, not nil
	}

	if err := store.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	trace, err := store.GetTrace(ctx, "trace-empty-attrs")
	if err != nil {
		t.Fatalf("get trace: %v", err)
	}

	got := trace.Spans[0]
	// Empty attributes should round-trip as nil or empty map — not cause errors.
	if len(got.Attributes) != 0 {
		t.Errorf("Attributes = %v, want nil or empty", got.Attributes)
	}
}

func TestIngestSpans_DuplicateAllowed(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	span := testSpan("dup-1", "trace-dup", storage.SpanKindLLM, "gpt-4o")

	// Ingest same span twice — should not error (Option C: no PK constraint).
	if err := store.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("first ingest: %v", err)
	}
	if err := store.IngestSpans(ctx, []storage.Span{span}); err != nil {
		t.Fatalf("second ingest (duplicate): %v", err)
	}

	// Both rows exist — OLAP convention, dedup at query time.
	trace, err := store.GetTrace(ctx, "trace-dup")
	if err != nil {
		t.Fatalf("get trace: %v", err)
	}
	if len(trace.Spans) != 2 {
		t.Errorf("span count = %d, want 2 (duplicates allowed)", len(trace.Spans))
	}
}

func TestSearchSpans_NameSubstring(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "t1", Name: "llm.chat.completion",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(50 * time.Millisecond),
			Duration: 50 * time.Millisecond, ProjectID: "proj-test",
		},
		{
			SpanID: "s2", TraceID: "t2", Name: "tool.search",
			Kind: storage.SpanKindTool, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(50 * time.Millisecond),
			Duration: 50 * time.Millisecond, ProjectID: "proj-test",
		},
		{
			SpanID: "s3", TraceID: "t3", Name: "agent.chat.orchestrator",
			Kind: storage.SpanKindAgent, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(50 * time.Millisecond),
			Duration: 50 * time.Millisecond, ProjectID: "proj-test",
		},
	}

	if err := store.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	// Search for "chat" — should match s1 and s3.
	result, err := store.SearchSpans(ctx, storage.SpanQuery{
		ProjectID:    "proj-test",
		StartTime:    now.Add(-10 * time.Second),
		EndTime:      now.Add(10 * time.Second),
		NameContains: "chat",
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}

	if len(result.Spans) != 2 {
		t.Fatalf("span count = %d, want 2 (matching 'chat')", len(result.Spans))
	}
}

func TestSearchSpans_NameWildcardEscape(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "t1", Name: "tokens_100%_used",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(50 * time.Millisecond),
			Duration: 50 * time.Millisecond, ProjectID: "proj-test",
		},
		{
			SpanID: "s2", TraceID: "t2", Name: "tokens_50_used",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now, EndTime: now.Add(50 * time.Millisecond),
			Duration: 50 * time.Millisecond, ProjectID: "proj-test",
		},
	}

	if err := store.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	// Search for "100%" — should match only s1, not s2.
	// Without ESCAPE, the % would act as wildcard and match both.
	result, err := store.SearchSpans(ctx, storage.SpanQuery{
		ProjectID:    "proj-test",
		StartTime:    now.Add(-10 * time.Second),
		EndTime:      now.Add(10 * time.Second),
		NameContains: "100%",
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}

	if len(result.Spans) != 1 {
		t.Fatalf("span count = %d, want 1 (only exact '100%%' match)", len(result.Spans))
	}
	if result.Spans[0].SpanID != "s1" {
		t.Errorf("SpanID = %q, want s1", result.Spans[0].SpanID)
	}
}

func TestQueryTraces_ModelFilter(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		testSpan("s1", "trace-gpt", storage.SpanKindLLM, "gpt-4o"),
		testSpan("s2", "trace-gem", storage.SpanKindLLM, "gemini-2.0"),
	}
	spans[0].StartTime = now.Add(-2 * time.Second)
	spans[0].EndTime = now.Add(-1 * time.Second)
	spans[1].StartTime = now.Add(-1 * time.Second)
	spans[1].EndTime = now

	if err := store.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := store.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-test",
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

func TestQueryTraces_ProviderFilter(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	s1 := testSpan("s1", "trace-oai", storage.SpanKindLLM, "gpt-4o")
	s1.GenAI.Provider = "openai"
	s1.StartTime = now.Add(-2 * time.Second)
	s1.EndTime = now.Add(-1 * time.Second)

	s2 := testSpan("s2", "trace-goog", storage.SpanKindLLM, "gemini-2.0")
	s2.GenAI.Provider = "google"
	s2.StartTime = now.Add(-1 * time.Second)
	s2.EndTime = now

	if err := store.IngestSpans(ctx, []storage.Span{s1, s2}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := store.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-test",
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

func TestQueryTraces_SearchFilter(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	spans := []storage.Span{
		{
			SpanID: "s1", TraceID: "trace-chat", Name: "llm.chat.completion",
			Kind: storage.SpanKindLLM, Status: storage.SpanStatusOK,
			StartTime: now.Add(-2 * time.Second), EndTime: now.Add(-1 * time.Second),
			Duration: time.Second, ProjectID: "proj-test",
			GenAI: &storage.GenAIAttributes{Model: "gpt-4o", Provider: "openai", CostUSD: 0.001},
		},
		{
			SpanID: "s2", TraceID: "trace-search", Name: "tool.search",
			Kind: storage.SpanKindTool, Status: storage.SpanStatusOK,
			StartTime: now.Add(-1 * time.Second), EndTime: now,
			Duration: time.Second, ProjectID: "proj-test",
			GenAI: &storage.GenAIAttributes{Model: "gpt-4o", Provider: "openai", CostUSD: 0.001},
		},
	}

	if err := store.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := store.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-test",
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

func TestQueryTraces_StatusFilterOK(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// trace-ok: all spans OK
	okSpan := testSpan("s-ok", "trace-ok", storage.SpanKindLLM, "gpt-4o")
	okSpan.Status = storage.SpanStatusOK
	okSpan.StartTime = now.Add(-3 * time.Second)
	okSpan.EndTime = now.Add(-2 * time.Second)

	// trace-err: has an error span
	errSpan := testSpan("s-err", "trace-err", storage.SpanKindLLM, "gpt-4o")
	errSpan.Status = storage.SpanStatusError
	errSpan.StartTime = now.Add(-1 * time.Second)
	errSpan.EndTime = now

	if err := store.IngestSpans(ctx, []storage.Span{okSpan, errSpan}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := store.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-test",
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

func TestQueryTraces_StatusFilterError(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// trace-ok: all spans OK
	okSpan := testSpan("s-ok", "trace-ok", storage.SpanKindLLM, "gpt-4o")
	okSpan.Status = storage.SpanStatusOK
	okSpan.StartTime = now.Add(-3 * time.Second)
	okSpan.EndTime = now.Add(-2 * time.Second)

	// trace-err: has an error span
	errSpan := testSpan("s-err", "trace-err", storage.SpanKindLLM, "gpt-4o")
	errSpan.Status = storage.SpanStatusError
	errSpan.StartTime = now.Add(-1 * time.Second)
	errSpan.EndTime = now

	if err := store.IngestSpans(ctx, []storage.Span{okSpan, errSpan}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := store.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-test",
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

func TestQueryTraces_JobIDFilter(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	s1 := testSpan("s1", "trace-job1", storage.SpanKindLLM, "gpt-4o")
	s1.JobID = "experiment-alpha"
	s1.StartTime = now.Add(-2 * time.Second)
	s1.EndTime = now.Add(-1 * time.Second)

	s2 := testSpan("s2", "trace-job2", storage.SpanKindLLM, "gpt-4o")
	s2.JobID = "experiment-beta"
	s2.StartTime = now.Add(-1 * time.Second)
	s2.EndTime = now

	if err := store.IngestSpans(ctx, []storage.Span{s1, s2}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := store.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-test",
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

func TestQueryTraces_PrimaryModelCumulativeCost(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// In a single trace:
	// Two spans for model-a: 0.06 each = 0.12 total (provider-a)
	// One span for model-b: 0.10 total (provider-b)
	// Even though model-b has a single higher-cost span (0.10 > 0.06),
	// model-a has the highest cumulative cost (0.12 > 0.10) and must win.
	s1 := testSpan("s1", "trace-cumul", storage.SpanKindLLM, "model-a")
	s1.GenAI.Provider = "provider-a"
	s1.GenAI.CostUSD = 0.06
	s1.StartTime = now.Add(-3 * time.Second)
	s1.EndTime = now.Add(-2 * time.Second)

	s2 := testSpan("s2", "trace-cumul", storage.SpanKindLLM, "model-a")
	s2.GenAI.Provider = "provider-a"
	s2.GenAI.CostUSD = 0.06
	s2.StartTime = now.Add(-2 * time.Second)
	s2.EndTime = now.Add(-1 * time.Second)

	s3 := testSpan("s3", "trace-cumul", storage.SpanKindLLM, "model-b")
	s3.GenAI.Provider = "provider-b"
	s3.GenAI.CostUSD = 0.10
	s3.StartTime = now.Add(-1 * time.Second)
	s3.EndTime = now

	if err := store.IngestSpans(ctx, []storage.Span{s1, s2, s3}); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	result, err := store.QueryTraces(ctx, storage.TraceQuery{
		ProjectID: "proj-test",
		StartTime: now.Add(-10 * time.Second),
		EndTime:   now.Add(10 * time.Second),
		PageSize:  10,
	})
	if err != nil {
		t.Fatalf("query traces: %v", err)
	}

	if len(result.Traces) != 1 {
		t.Fatalf("trace count = %d, want 1", len(result.Traces))
	}
	tr := result.Traces[0]
	if tr.PrimaryModel != "model-a" {
		t.Errorf("primary_model = %q, want model-a (cumulative 0.12 > 0.10)", tr.PrimaryModel)
	}
	if tr.PrimaryProvider != "provider-a" {
		t.Errorf("primary_provider = %q, want provider-a (cumulative 0.12 > 0.10)", tr.PrimaryProvider)
	}
}

func TestQueryTraces_AllFiltersSimultaneously(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	createSpan := func(id, traceID, project, user, tenant, env, model, provider, name, jobID string, status storage.SpanStatus, tOffset time.Duration) storage.Span {
		sp := testSpan(id, traceID, storage.SpanKindLLM, model)
		sp.ProjectID = project
		sp.UserID = user
		sp.TenantID = tenant
		sp.Environment = env
		sp.GenAI.Provider = provider
		sp.Name = name
		sp.JobID = jobID
		sp.Status = status
		sp.StartTime = now.Add(tOffset)
		sp.EndTime = sp.StartTime.Add(50 * time.Millisecond)
		return sp
	}

	// Target trace: matches ALL filters
	sTarget := createSpan("s-target", "trace-target", "proj-alpha", "alice@example.com", "tenant-corp", "prod", "gpt-4o", "openai", "rag.query.search", "job-42", storage.SpanStatusError, 0)

	// Non-matching traces: each differs by exactly one filter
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

	if err := store.IngestSpans(ctx, spans); err != nil {
		t.Fatalf("ingest failed: %v", err)
	}

	res, err := store.QueryTraces(ctx, storage.TraceQuery{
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

func TestNewFileStoreRestrictsPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support POSIX permission bits")
	}
	path := filepath.Join(t.TempDir(), "spans.duckdb")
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
