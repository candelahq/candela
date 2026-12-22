package doris

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/candelahq/candela/pkg/storage"
	"github.com/candelahq/candela/pkg/storage/postgres"
)

func TestEncodeNDJSONLine_ZeroPHIAndCanonicalSchema(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 20, 30, 123456000, time.UTC)
	sp := storage.Span{
		SpanID:        "span-1",
		TraceID:       "trace-1",
		ParentSpanID:  "root-0",
		Name:          "openai.chat",
		Kind:          storage.SpanKindLLM,
		Status:        storage.SpanStatusOK,
		StatusMessage: "",
		StartTime:     now,
		EndTime:       now.Add(250 * time.Millisecond),
		Duration:      250 * time.Millisecond,
		ProjectID:     "proj-1",
		Environment:   "prod",
		ServiceName:   "gateway",
		UserID:        "alice@example.com",
		SessionID:     "sess-1",
		TenantID:      "tenant-1",
		JobID:         "job-1",
		TraceGroup:    "grp-1",
		GenAI: &storage.GenAIAttributes{
			Model:               "gpt-4o",
			Provider:            "openai",
			InputTokens:         100,
			OutputTokens:        50,
			TotalTokens:         150,
			PromptTokens:        100,
			CacheReadTokens:     20,
			CacheCreationTokens: 10,
			ThinkingTokens:      5,
			CostUSD:             0.0125,
			CacheCostUSD:        0.001,
			InputRate:           2.5,
			OutputRate:          10.0,
			DiscountPercent:     0.1,
			GlobalDiscount:      0.05,
			InputContent:        "SECRET PROMPT PHI",
			OutputContent:       "SECRET COMPLETION PHI",
			ReasoningContent:    "SECRET REASONING PHI",
		},
		Labels: map[string]string{
			"env":           "prod",
			"gen_ai.prompt": "should-be-stripped",
		},
		Attributes: map[string]string{
			"http.request_id":   "req-1",
			"gen_ai.completion": "should-be-stripped",
			"reasoning_content": "should-be-stripped",
		},
	}

	line, err := encodeNDJSONLine(sp)
	if err != nil {
		t.Fatalf("encodeNDJSONLine: %v", err)
	}
	raw := string(line)
	for _, forbidden := range []string{
		"SECRET PROMPT PHI",
		"SECRET COMPLETION PHI",
		"SECRET REASONING PHI",
		"should-be-stripped",
		"input_content",
		"output_content",
		"reasoning_content",
	} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("NDJSON must not contain %q, got: %s", forbidden, raw)
		}
	}

	var decoded map[string]any
	if err := json.Unmarshal(line, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded["start_time"] != "2026-12-12 10:20:30.123456" {
		t.Errorf("start_time = %v", decoded["start_time"])
	}
	if decoded["duration_ms"] != float64(250) {
		t.Errorf("duration_ms = %v", decoded["duration_ms"])
	}
	if decoded["status"] != "OK" {
		t.Errorf("status = %v", decoded["status"])
	}
	if decoded["model"] != "gpt-4o" || decoded["provider"] != "openai" {
		t.Errorf("model/provider = %v/%v", decoded["model"], decoded["provider"])
	}
	if decoded["job_id"] != "job-1" || decoded["tenant_id"] != "tenant-1" {
		t.Errorf("job_id/tenant_id = %v/%v", decoded["job_id"], decoded["tenant_id"])
	}
}

func TestWriter_StreamLoadRedirectWithAuthPattern(t *testing.T) {
	var beAuth atomic.Value
	var beBody atomic.Value
	var beHeaders http.Header

	beSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		beAuth.Store(r.Header.Get("Authorization"))
		beHeaders = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		beBody.Store(string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Status":"Success","Message":"OK"}`))
	}))
	defer beSrv.Close()

	feSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/candela/llm_spans/_stream_load" {
			http.Error(w, "bad path", http.StatusNotFound)
			return
		}
		http.Redirect(w, r, beSrv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer feSrv.Close()

	beURL, _ := url.Parse(beSrv.URL)
	feURL, _ := url.Parse(feSrv.URL)
	// Use distinct hostname (localhost vs 127.0.0.1) so AllowedBEHostPattern is
	// exercised across distinct hosts.
	feHostURL := "http://localhost:" + feURL.Port()
	w, err := NewWriter(WriterConfig{
		FEURL:                feHostURL,
		Database:             "internal.candela",
		Table:                "llm_spans",
		Username:             "writer_user",
		Password:             "writer_pass",
		AllowedBEHostPattern: beURL.Host,
		FlushInterval:        time.Hour,
		FlushRows:            2,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	// 1 span stays buffered (< FlushRows=2).
	if err := w.IngestSpans(context.Background(), []storage.Span{
		{SpanID: "s1", TraceID: "t1", Name: "chat", StartTime: time.Now().UTC(), EndTime: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("IngestSpans 1: %v", err)
	}
	if beAuth.Load() != nil {
		t.Fatal("expected first span to remain buffered before threshold")
	}

	// 2nd span triggers coalescer flush.
	if err := w.IngestSpans(context.Background(), []storage.Span{
		{SpanID: "s2", TraceID: "t1", Name: "chat", StartTime: time.Now().UTC(), EndTime: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("IngestSpans 2: %v", err)
	}

	gotAuth, _ := beAuth.Load().(string)
	if !strings.HasPrefix(gotAuth, "Basic ") {
		t.Fatalf("BE did not receive Basic Auth on allowed redirect, got %q", gotAuth)
	}
	if beHeaders.Get("format") != "json" || beHeaders.Get("read_json_by_line") != "true" || beHeaders.Get("group_commit") != "sync_mode" {
		t.Errorf("unexpected stream load headers: %v", beHeaders)
	}
	gotBody, _ := beBody.Load().(string)
	lines := strings.Split(strings.TrimSpace(gotBody), "\n")
	if len(lines) != 2 {
		t.Errorf("expected 2 NDJSON lines, got %d: %q", len(lines), gotBody)
	}
}

func TestWriter_StreamLoadRejectsDisallowedRedirect(t *testing.T) {
	var evilCalled atomic.Bool
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilCalled.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	feSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/api/candela/llm_spans/_stream_load", http.StatusTemporaryRedirect)
	}))
	defer feSrv.Close()

	w, err := NewWriter(WriterConfig{
		FEURL:                feSrv.URL,
		Database:             "candela",
		Table:                "llm_spans",
		Username:             "writer_user",
		Password:             "writer_pass",
		AllowedBEHostPattern: "*.doris.svc.cluster.local:8040",
		FlushInterval:        time.Hour,
		FlushRows:            1,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	err = w.IngestSpans(context.Background(), []storage.Span{
		{SpanID: "s1", TraceID: "t1", Name: "chat", StartTime: time.Now().UTC(), EndTime: time.Now().UTC()},
	})
	if err == nil || !strings.Contains(err.Error(), "disallowed host") {
		t.Fatalf("expected disallowed host redirect error, got: %v", err)
	}
	if evilCalled.Load() {
		t.Fatal("evil redirect target must never be contacted")
	}
}

func TestMatchHostPattern(t *testing.T) {
	tests := []struct {
		hostPort string
		pattern  string
		want     bool
	}{
		{"doris-be-0.doris.svc.cluster.local:8040", "*.doris.svc.cluster.local:8040", true},
		{"doris-be-0.doris.svc.cluster.local:9090", "*.doris.svc.cluster.local:8040", false},
		{"doris-be-0.doris.svc.cluster.local:8040", "*.doris.svc.cluster.local", true},
		{"evil.com:8040", "*.doris.svc.cluster.local:8040", false},
		{"127.0.0.1:18040", "127.0.0.1:*", true},
	}
	for _, tc := range tests {
		if got := matchHostPattern(tc.hostPort, tc.pattern); got != tc.want {
			t.Errorf("matchHostPattern(%q, %q) = %v, want %v", tc.hostPort, tc.pattern, got, tc.want)
		}
	}
}

func TestSanitizeTableRef(t *testing.T) {
	ref, err := sanitizeTableRef("internal.candela", "llm_spans")
	if err != nil || ref != "`internal`.`candela`.`llm_spans`" {
		t.Fatalf("got (%q, %v)", ref, err)
	}
	if _, err := sanitizeTableRef("candela; DROP TABLE", "llm_spans"); err == nil {
		t.Error("expected SQL injection identifier to be rejected")
	}
}

type mockHotSource struct {
	cursor postgres.SyncCursor
	spans  []storage.Span
}

func (m *mockHotSource) GetDorisSyncCursor(context.Context, string) (*postgres.SyncCursor, error) {
	c := m.cursor
	return &c, nil
}

func (m *mockHotSource) UpdateDorisSyncCursor(_ context.Context, _ string, cursor postgres.SyncCursor) error {
	m.cursor = cursor
	return nil
}

func (m *mockHotSource) ReadSpansAfterCursor(_ context.Context, cursor postgres.SyncCursor, limit int) ([]storage.Span, error) {
	var out []storage.Span
	for _, sp := range m.spans {
		if cursor.LastSyncedStartTime.IsZero() ||
			sp.StartTime.After(cursor.LastSyncedStartTime) ||
			(sp.StartTime.Equal(cursor.LastSyncedStartTime) && sp.SpanID > cursor.LastSyncedSpanID) {
			out = append(out, sp)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

type mockBackfillTarget struct {
	ingested []storage.Span
	flushErr error
}

func (m *mockBackfillTarget) IngestSpans(_ context.Context, spans []storage.Span) error {
	m.ingested = append(m.ingested, spans...)
	return nil
}

func (m *mockBackfillTarget) Flush(context.Context) error {
	return m.flushErr
}

func TestBackfillWorker_AdvancesCursorOnlyOnFlushSuccess(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	src := &mockHotSource{
		spans: []storage.Span{
			{SpanID: "s1", TraceID: "t1", StartTime: t0},
			{SpanID: "s2", TraceID: "t2", StartTime: t0.Add(time.Minute)},
		},
	}
	target := &mockBackfillTarget{flushErr: errors.New("doris unavailable")}
	w := NewBackfillWorker(src, target, BackfillConfig{BatchSize: 10})

	// Failed flush must NOT advance cursor.
	if _, err := w.RunOnce(context.Background()); err == nil {
		t.Fatal("expected RunOnce to fail when Flush fails")
	}
	if !src.cursor.LastSyncedStartTime.IsZero() {
		t.Fatalf("cursor advanced despite flush failure: %+v", src.cursor)
	}

	// Now succeed -> cursor advances to s2.
	target.flushErr = nil
	target.ingested = nil
	n, err := w.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if n != 2 {
		t.Errorf("synced = %d, want 2", n)
	}
	if src.cursor.LastSyncedSpanID != "s2" || !src.cursor.LastSyncedStartTime.Equal(t0.Add(time.Minute)) {
		t.Errorf("unexpected cursor: %+v", src.cursor)
	}

	// Next run has 0 new spans.
	n2, err := w.RunOnce(context.Background())
	if err != nil || n2 != 0 {
		t.Errorf("second RunOnce = (%d, %v), want (0, nil)", n2, err)
	}
}

func TestEncodeNDJSONLine_EmptyMapsNonNullAndKindTaskID(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	t.Run("nil_maps_and_only_phi_keys_serialize_as_empty_objects", func(t *testing.T) {
		sp := storage.Span{
			SpanID:     "span-empty",
			TraceID:    "trace-empty",
			Name:       "llm.call",
			Kind:       storage.SpanKindAgent,
			StartTime:  now,
			EndTime:    now.Add(10 * time.Millisecond),
			Labels:     nil,
			Attributes: map[string]string{"gen_ai.prompt": "SECRET", "gen_ai.completion": "SECRET"},
			GenAI: &storage.GenAIAttributes{
				InputContent:     "PHI",
				OutputContent:    "PHI",
				ReasoningContent: "PHI",
			},
		}
		line, err := encodeNDJSONLine(sp)
		if err != nil {
			t.Fatalf("encodeNDJSONLine: %v", err)
		}
		raw := string(line)
		for _, required := range []string{`"labels":{}`, `"attributes":{}`, `"kind":"AGENT"`, `"task_id":""`} {
			if !strings.Contains(raw, required) {
				t.Errorf("NDJSON missing %s in %s", required, raw)
			}
		}
		for _, forbidden := range []string{"PHI", "SECRET", "input_content", "output_content", "reasoning_content", `"labels":null`, `"attributes":null`} {
			if strings.Contains(raw, forbidden) {
				t.Errorf("NDJSON must not contain %s in %s", forbidden, raw)
			}
		}
	})

	t.Run("task_id_prefers_job_id_then_labels_then_attributes", func(t *testing.T) {
		cases := []struct {
			name string
			sp   storage.Span
			want string
		}{
			{
				name: "job_id",
				sp:   storage.Span{SpanID: "1", TraceID: "t", StartTime: now, JobID: "job-123", Labels: map[string]string{"task_id": "lbl-1"}},
				want: "job-123",
			},
			{
				name: "label_task_id",
				sp:   storage.Span{SpanID: "2", TraceID: "t", StartTime: now, Labels: map[string]string{"task_id": "lbl-2"}, Attributes: map[string]string{"task_id": "attr-2"}},
				want: "lbl-2",
			},
			{
				name: "attr_task_id",
				sp:   storage.Span{SpanID: "3", TraceID: "t", StartTime: now, Attributes: map[string]string{"task_id": "attr-3"}},
				want: "attr-3",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				line, err := encodeNDJSONLine(tc.sp)
				if err != nil {
					t.Fatalf("encodeNDJSONLine: %v", err)
				}
				var decoded map[string]any
				if err := json.Unmarshal(line, &decoded); err != nil {
					t.Fatalf("Unmarshal: %v", err)
				}
				if decoded["task_id"] != tc.want {
					t.Errorf("task_id = %v, want %q", decoded["task_id"], tc.want)
				}
			})
		}
	})
}

func TestEncodeNDJSONLine_StripsPrefixedPHIAndErrorStatusMessage(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	sp := storage.Span{
		SpanID:        "s-err",
		TraceID:       "t-err",
		Name:          "llm.call",
		Status:        storage.SpanStatusError,
		StatusMessage: "upstream rejected prompt containing SSN 123-45-6789",
		StartTime:     now,
		EndTime:       now.Add(5 * time.Millisecond),
		Labels: map[string]string{
			"gen_ai.prompt.0.content": "SECRET_PROMPT",
			"input.text":              "SECRET_INPUT",
			"env":                     "prod",
		},
		Attributes: map[string]string{
			"gen_ai.completion.0.text": "SECRET_COMPLETION",
			"output.text":              "SECRET_OUTPUT",
			"input_tokens":             "42",
		},
	}
	line, err := encodeNDJSONLine(sp)
	if err != nil {
		t.Fatalf("encodeNDJSONLine: %v", err)
	}
	raw := string(line)
	for _, forbidden := range []string{"SSN 123-45-6789", "SECRET_PROMPT", "SECRET_INPUT", "SECRET_COMPLETION", "SECRET_OUTPUT"} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("NDJSON must not contain %q, got %s", forbidden, raw)
		}
	}
	if !strings.Contains(raw, `"env":"prod"`) || !strings.Contains(raw, `"input_tokens":"42"`) {
		t.Errorf("non-PHI keys should be preserved, got %s", raw)
	}
}

func TestWriter_RequeuesOnFailureAndRespectsContextCancel(t *testing.T) {
	var failReq atomic.Bool
	failReq.Store(true)
	var received atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failReq.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("busy"))
			return
		}
		received.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Status":"Success","Message":"OK"}`))
	}))
	defer srv.Close()

	w, err := NewWriter(WriterConfig{
		FEURL:         srv.URL,
		FlushInterval: time.Hour,
		FlushRows:     10,
		FlushBytes:    1024 * 1024,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	if err := w.IngestSpans(context.Background(), []storage.Span{
		{SpanID: "s1", TraceID: "t1", Name: "chat", StartTime: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("IngestSpans: %v", err)
	}

	// First flush fails -> payload must be re-enqueued.
	if err := w.Flush(context.Background()); err == nil {
		t.Fatal("expected Flush to fail on 503")
	}

	// Second flush succeeds -> re-queued payload is delivered.
	failReq.Store(false)
	if err := w.Flush(context.Background()); err != nil {
		t.Fatalf("second Flush failed: %v", err)
	}
	if received.Load() != 1 {
		t.Fatalf("received = %d, want 1", received.Load())
	}

	// Cancelled context returns promptly instead of blocking forever on flushSem.
	w.flushSem <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := w.Flush(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expected DeadlineExceeded when flushSem held, got %v", err)
	}
	<-w.flushSem
}

func TestWriter_RejectsInvalidJSONAndHTTPSDowngrade(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-json"))
	}))
	defer srv.Close()

	w, err := NewWriter(WriterConfig{
		FEURL:         srv.URL,
		FlushInterval: time.Hour,
		FlushRows:     10,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	_ = w.IngestSpans(context.Background(), []storage.Span{{SpanID: "s1", TraceID: "t1", StartTime: time.Now().UTC()}})
	if err := w.Flush(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Fatalf("expected invalid JSON error, got %v", err)
	}

	// Verify HTTPS -> HTTP downgrade rejection in CheckRedirect using the allowed host.
	srvURL, _ := url.Parse(srv.URL)
	httpsReq, _ := http.NewRequest(http.MethodPut, "https://"+srvURL.Host+"/api/candela/llm_spans/_stream_load", nil)
	httpTarget, _ := http.NewRequest(http.MethodPut, "http://"+srvURL.Host+"/api/candela/llm_spans/_stream_load", nil)
	if err := w.httpClient.CheckRedirect(httpTarget, []*http.Request{httpsReq}); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected CheckRedirect to reject https -> http downgrade, got %v", err)
	}
}

func TestBackfillWorker_SendBatchSyncNoDuplicatesOnRetry(t *testing.T) {
	var failReq atomic.Bool
	failReq.Store(true)
	var bodies []string
	var groupCommits []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		groupCommits = append(groupCommits, r.Header.Get("group_commit"))
		if failReq.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("busy"))
			return
		}
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Status":"Success","Message":"OK"}`))
	}))
	defer srv.Close()

	writer, err := NewWriter(WriterConfig{
		FEURL:         srv.URL,
		FlushInterval: time.Hour,
		FlushRows:     100,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer func() { _ = writer.Close() }()

	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	src := &mockHotSource{
		spans: []storage.Span{
			{SpanID: "s1", TraceID: "t1", StartTime: t0, EndTime: t0.Add(time.Millisecond)},
			{SpanID: "s2", TraceID: "t2", StartTime: t0.Add(time.Minute), EndTime: t0.Add(time.Minute + time.Millisecond)},
		},
	}
	bf := NewBackfillWorker(src, writer, BackfillConfig{BatchSize: 10})

	// First RunOnce fails -> cursor stays zero and writer buffer stays empty (no requeue).
	if _, err := bf.RunOnce(context.Background()); err == nil {
		t.Fatal("expected first RunOnce to fail on 503")
	}
	if !src.cursor.LastSyncedStartTime.IsZero() {
		t.Fatalf("cursor advanced despite sync failure: %+v", src.cursor)
	}
	writer.mu.Lock()
	bufLen := writer.buf.Len()
	rowCount := writer.rowCount
	writer.mu.Unlock()
	if bufLen != 0 || rowCount != 0 {
		t.Fatalf("failed SendBatchSync must not buffer/requeue spans, got bufLen=%d rowCount=%d", bufLen, rowCount)
	}

	// Second RunOnce succeeds -> server receives exactly the 2 spans once, no duplicates.
	failReq.Store(false)
	n, err := bf.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if n != 2 {
		t.Fatalf("synced = %d, want 2", n)
	}
	if len(bodies) != 1 {
		t.Fatalf("expected 1 successful stream load body, got %d", len(bodies))
	}
	lines := strings.Split(strings.TrimSpace(bodies[0]), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected exactly 2 NDJSON lines (no duplicates), got %d: %q", len(lines), bodies[0])
	}
	for i, gc := range groupCommits {
		if gc != "sync_mode" {
			t.Errorf("request %d group_commit = %q, want sync_mode", i, gc)
		}
	}
}

type capturedQuery struct {
	query string
	args  []driver.NamedValue
}

type queryCaptureStore struct {
	mu      sync.Mutex
	queries []capturedQuery
}

func (s *queryCaptureStore) record(q string, args []driver.NamedValue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([]driver.NamedValue, len(args))
	copy(copied, args)
	s.queries = append(s.queries, capturedQuery{query: q, args: copied})
}

type captureDriver struct{}

type captureConnector struct {
	store *queryCaptureStore
}

func (c *captureConnector) Connect(context.Context) (driver.Conn, error) {
	return &captureConn{store: c.store}, nil
}

func (c *captureConnector) Driver() driver.Driver { return captureDriver{} }

func (d captureDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("unused")
}

type captureConn struct {
	store *queryCaptureStore
}

func (c *captureConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *captureConn) Close() error                        { return nil }
func (c *captureConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func (c *captureConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.store.record(query, args)
	if strings.Contains(strings.ToUpper(query), "SELECT COUNT(*)") {
		return &captureRows{cols: []string{"cnt"}, data: [][]driver.Value{{int64(0)}}}, nil
	}
	return &captureRows{cols: []string{"empty"}}, nil
}

type captureRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *captureRows) Columns() []string { return r.cols }
func (r *captureRows) Close() error      { return nil }
func (r *captureRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestFormatReaderDSN_EnablesInterpolateParams(t *testing.T) {
	dsn, err := formatReaderDSN("candela_reader:pw@tcp(doris-fe.doris.svc.cluster.local:9030)/candela")
	if err != nil {
		t.Fatalf("formatReaderDSN: %v", err)
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("ParseDSN(%q): %v", dsn, err)
	}
	if !cfg.InterpolateParams {
		t.Errorf("InterpolateParams = false, want true (dsn=%q)", dsn)
	}
	if !cfg.ParseTime {
		t.Errorf("ParseTime = false, want true")
	}
	if cfg.Loc != time.UTC {
		t.Errorf("Loc = %v, want UTC", cfg.Loc)
	}
	if _, err := formatReaderDSN("not-a-valid-dsn://["); err == nil {
		t.Fatal("expected invalid DSN error")
	}
}

func TestReader_QueriesInlineIntegerLimitWithoutPlaceholders(t *testing.T) {
	store := &queryCaptureStore{}
	db := sql.OpenDB(&captureConnector{store: store})
	defer func() { _ = db.Close() }()

	r, err := NewReaderWithDB(db, "internal.candela", "llm_spans")
	if err != nil {
		t.Fatalf("NewReaderWithDB: %v", err)
	}

	now := time.Now().UTC()
	qWindow := storage.UsageQuery{StartTime: now.Add(-time.Hour), EndTime: now}

	if _, err := r.QueryTraces(context.Background(), storage.TraceQuery{
		StartTime: qWindow.StartTime,
		EndTime:   qWindow.EndTime,
		PageSize:  25,
	}); err != nil {
		t.Fatalf("QueryTraces: %v", err)
	}
	if _, err := r.SearchSpans(context.Background(), storage.SpanQuery{
		StartTime: qWindow.StartTime,
		EndTime:   qWindow.EndTime,
		PageSize:  10,
	}); err != nil {
		t.Fatalf("SearchSpans: %v", err)
	}
	if _, err := r.GetUserLeaderboard(context.Background(), qWindow, 7); err != nil {
		t.Fatalf("GetUserLeaderboard: %v", err)
	}

	expectedLimits := []string{"LIMIT 26", "LIMIT 11", "LIMIT 7"}
	var checked int
	for _, q := range store.queries {
		if strings.Contains(q.query, "LIMIT ?") {
			t.Fatalf("query must not contain parameterized LIMIT ?: %s", q.query)
		}
		if strings.Contains(q.query, "LIMIT ") {
			if checked >= len(expectedLimits) {
				t.Fatalf("unexpected extra LIMIT query: %s", q.query)
			}
			if !strings.Contains(q.query, expectedLimits[checked]) {
				t.Errorf("query %d missing %q in:\n%s", checked, expectedLimits[checked], q.query)
			}
			checked++
		}
	}
	if checked != len(expectedLimits) {
		t.Fatalf("checked %d LIMIT queries, want %d", checked, len(expectedLimits))
	}
}

func TestWriter_ExplicitGroupCommitOverride(t *testing.T) {
	var gotGroupCommit atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotGroupCommit.Store(r.Header.Get("group_commit"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Status":"Success","Message":"OK"}`))
	}))
	defer srv.Close()

	w, err := NewWriter(WriterConfig{
		FEURL:         srv.URL,
		FlushInterval: time.Hour,
		FlushRows:     1,
		GroupCommit:   "off_mode",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	if err := w.IngestSpans(context.Background(), []storage.Span{
		{SpanID: "s1", TraceID: "t1", Name: "chat", StartTime: time.Now().UTC(), EndTime: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("IngestSpans: %v", err)
	}
	if gc, _ := gotGroupCommit.Load().(string); gc != "off_mode" {
		t.Fatalf("group_commit header = %q, want off_mode", gc)
	}
}
