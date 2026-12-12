package tiered

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

type stubStore struct {
	name          string
	ingested      []storage.Span
	ingestErr     error
	traces        map[string]*storage.Trace
	queryCalls    int
	searchCalls   int
	usageCalls    int
	modelCalls    int
	userLBCalls   int
	tenantLBCalls int
	jobLBCalls    int
}

func (s *stubStore) IngestSpans(_ context.Context, spans []storage.Span) error {
	if s.ingestErr != nil {
		return s.ingestErr
	}
	s.ingested = append(s.ingested, spans...)
	return nil
}

func (s *stubStore) GetTrace(_ context.Context, traceID string) (*storage.Trace, error) {
	if tr, ok := s.traces[traceID]; ok {
		return tr, nil
	}
	return nil, fmt.Errorf("trace %s: %w", traceID, storage.ErrNotFound)
}

func (s *stubStore) QueryTraces(context.Context, storage.TraceQuery) (*storage.TraceResult, error) {
	s.queryCalls++
	return &storage.TraceResult{TotalCount: 1}, nil
}

func (s *stubStore) SearchSpans(context.Context, storage.SpanQuery) (*storage.SpanResult, error) {
	s.searchCalls++
	return &storage.SpanResult{}, nil
}

func (s *stubStore) GetUsageSummary(context.Context, storage.UsageQuery) (*storage.UsageSummary, error) {
	s.usageCalls++
	return &storage.UsageSummary{}, nil
}

func (s *stubStore) GetModelBreakdown(context.Context, storage.UsageQuery) ([]storage.ModelUsage, error) {
	s.modelCalls++
	return nil, nil
}

func (s *stubStore) GetUserLeaderboard(context.Context, storage.UsageQuery, int) ([]storage.UserUsageSummary, error) {
	s.userLBCalls++
	return nil, nil
}

func (s *stubStore) GetTenantLeaderboard(context.Context, storage.UsageQuery, int) ([]storage.TenantUsageSummary, error) {
	s.tenantLBCalls++
	return nil, nil
}

func (s *stubStore) GetJobLeaderboard(context.Context, storage.UsageQuery, int) ([]storage.JobUsageSummary, error) {
	s.jobLBCalls++
	return nil, nil
}

func (s *stubStore) Ping(context.Context) error { return nil }
func (s *stubStore) Close() error               { return nil }

func TestTiered_RoutingByHotWindow(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	hot := &stubStore{
		name:   "hot",
		traces: map[string]*storage.Trace{"hot-trace": {TraceID: "hot-trace"}},
	}
	cold := &stubStore{
		name:   "cold",
		traces: map[string]*storage.Trace{"cold-trace": {TraceID: "cold-trace"}},
	}

	ts, err := New(Config{
		Hot:           hot,
		ColdReader:    cold,
		ColdWriter:    cold,
		HotWindowDays: 7,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts.nowFn = func() time.Time { return now }

	ctx := context.Background()

	// Writes go to both hot and cold.
	if err := ts.IngestSpans(ctx, []storage.Span{{SpanID: "s1"}}); err != nil {
		t.Fatalf("IngestSpans: %v", err)
	}
	if len(hot.ingested) != 1 || len(cold.ingested) != 1 {
		t.Fatalf("expected writes in both tiers: hot=%d cold=%d", len(hot.ingested), len(cold.ingested))
	}

	// GetTrace checks hot first, falls back to cold.
	trHot, err := ts.GetTrace(ctx, "hot-trace")
	if err != nil || trHot.TraceID != "hot-trace" {
		t.Fatalf("GetTrace hot = (%+v, %v)", trHot, err)
	}
	trCold, err := ts.GetTrace(ctx, "cold-trace")
	if err != nil || trCold.TraceID != "cold-trace" {
		t.Fatalf("GetTrace cold = (%+v, %v)", trCold, err)
	}

	// <= 7d routes to hot.
	_, _ = ts.QueryTraces(ctx, storage.TraceQuery{StartTime: now.Add(-48 * time.Hour), EndTime: now})
	_, _ = ts.SearchSpans(ctx, storage.SpanQuery{StartTime: now.Add(-7 * 24 * time.Hour), EndTime: now})
	_, _ = ts.GetUsageSummary(ctx, storage.UsageQuery{StartTime: now.Add(-24 * time.Hour), EndTime: now})
	_, _ = ts.GetModelBreakdown(ctx, storage.UsageQuery{StartTime: now.Add(-24 * time.Hour), EndTime: now})
	_, _ = ts.GetUserLeaderboard(ctx, storage.UsageQuery{StartTime: now.Add(-24 * time.Hour), EndTime: now}, 10)
	_, _ = ts.GetTenantLeaderboard(ctx, storage.UsageQuery{StartTime: now.Add(-24 * time.Hour), EndTime: now}, 10)
	_, _ = ts.GetJobLeaderboard(ctx, storage.UsageQuery{StartTime: now.Add(-24 * time.Hour), EndTime: now}, 10)

	if hot.queryCalls != 1 || hot.searchCalls != 1 || hot.usageCalls != 1 || hot.modelCalls != 1 ||
		hot.userLBCalls != 1 || hot.tenantLBCalls != 1 || hot.jobLBCalls != 1 {
		t.Errorf("expected all <=7d queries on hot, got %+v", hot)
	}
	if cold.queryCalls != 0 || cold.searchCalls != 0 || cold.usageCalls != 0 {
		t.Errorf("expected 0 <=7d queries on cold, got %+v", cold)
	}

	// > 7d (and cross-boundary 30d) routes to cold.
	_, _ = ts.QueryTraces(ctx, storage.TraceQuery{StartTime: now.Add(-30 * 24 * time.Hour), EndTime: now})
	_, _ = ts.SearchSpans(ctx, storage.SpanQuery{StartTime: now.Add(-8 * 24 * time.Hour), EndTime: now.Add(-7 * 24 * time.Hour)})
	_, _ = ts.GetUsageSummary(ctx, storage.UsageQuery{StartTime: now.Add(-14 * 24 * time.Hour), EndTime: now})
	if cold.queryCalls != 1 || cold.searchCalls != 1 || cold.usageCalls != 1 {
		t.Errorf("expected >7d/cross-boundary queries on cold, got %+v", cold)
	}
}

func TestTiered_ColdIngestFailureDoesNotFailHotAndMergesSplitTrace(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	hot := &stubStore{
		name: "hot",
		traces: map[string]*storage.Trace{
			"split-trace": {
				TraceID: "split-trace",
				Spans: []storage.Span{
					{
						SpanID:       "child-1",
						TraceID:      "split-trace",
						ParentSpanID: "root-1",
						Name:         "child.call",
						StartTime:    now,
						EndTime:      now.Add(10 * time.Millisecond),
						GenAI:        &storage.GenAIAttributes{TotalTokens: 20, CostUSD: 0.01},
					},
				},
			},
		},
	}
	cold := &stubStore{
		name:      "cold",
		ingestErr: fmt.Errorf("doris 503"),
		traces: map[string]*storage.Trace{
			"split-trace": {
				TraceID: "split-trace",
				Spans: []storage.Span{
					{
						SpanID:       "root-1",
						TraceID:      "split-trace",
						ParentSpanID: "",
						Name:         "agent.root",
						StartTime:    now.Add(-8 * 24 * time.Hour),
						EndTime:      now.Add(10 * time.Millisecond),
					},
					{
						SpanID:       "child-1",
						TraceID:      "split-trace",
						ParentSpanID: "root-1",
						Name:         "child.call.cold",
						StartTime:    now,
						EndTime:      now.Add(10 * time.Millisecond),
					},
				},
			},
		},
	}

	ts, err := New(Config{Hot: hot, ColdReader: cold, ColdWriter: cold, HotWindowDays: 7})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Cold ingest error must be swallowed (logged as warning) when hot succeeds.
	if err := ts.IngestSpans(context.Background(), []storage.Span{{SpanID: "s1"}}); err != nil {
		t.Fatalf("IngestSpans should succeed when hot succeeds despite cold error, got: %v", err)
	}
	if len(hot.ingested) != 1 {
		t.Fatalf("hot ingested = %d, want 1", len(hot.ingested))
	}

	// Split trace missing root in hot merges deduplicated spans from cold.
	merged, err := ts.GetTrace(context.Background(), "split-trace")
	if err != nil {
		t.Fatalf("GetTrace split-trace: %v", err)
	}
	if merged.SpanCount != 2 || len(merged.Spans) != 2 {
		t.Fatalf("expected 2 merged spans, got %d", merged.SpanCount)
	}
	if merged.RootSpanName != "agent.root" {
		t.Errorf("RootSpanName = %q, want agent.root", merged.RootSpanName)
	}
	if merged.Spans[1].Name != "child.call" {
		t.Errorf("expected hot span copy to win deduplication, got %q", merged.Spans[1].Name)
	}
}
