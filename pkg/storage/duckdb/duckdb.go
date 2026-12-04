package duckdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/candelahq/candela/pkg/storage"
	"github.com/duckdb/duckdb-go/v2"
)

// Store implements storage.TraceStore for DuckDB.
// DuckDB is the default local development backend — zero external dependencies,
// columnar analytical performance for aggregation queries.
type Store struct {
	db      *sql.DB
	writeMu sync.Mutex
}

var _ storage.TraceStore = (*Store)(nil) // satisfies both SpanWriter + SpanReader

// Config holds DuckDB connection settings.
type Config struct {
	Path string `yaml:"path" json:"path"` // e.g. "candela.duckdb"
}

// New creates a new DuckDB-backed TraceStore.
func New(cfg Config) (*Store, error) {
	if cfg.Path == "" {
		cfg.Path = "candela.duckdb"
	}

	db, err := sql.Open("duckdb", cfg.Path)
	if err != nil {
		return nil, fmt.Errorf("opening duckdb: %w", err)
	}
	// DuckDB does not support concurrent writers; serialize connection pool to prevent data corruption.
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("running migrations: %w", err)
	}

	// Spans contain LLM prompts/responses — restrict to owner-only (#578).
	storage.RestrictFilePermissions(cfg.Path)

	slog.Info("DuckDB store initialized", "path", cfg.Path)
	return s, nil
}

func (s *Store) migrate() error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS spans (
			span_id        VARCHAR NOT NULL,
			trace_id       VARCHAR NOT NULL,
			parent_span_id VARCHAR DEFAULT '',
			name           VARCHAR NOT NULL,
			kind           INTEGER DEFAULT 0,
			status         INTEGER DEFAULT 0,
			status_message VARCHAR DEFAULT '',
			start_time     TIMESTAMP NOT NULL,
			end_time       TIMESTAMP NOT NULL,
			duration_ns    BIGINT DEFAULT 0,
			project_id     VARCHAR DEFAULT '',
			environment    VARCHAR DEFAULT '',
			service_name   VARCHAR DEFAULT '',
			user_id        VARCHAR DEFAULT '',

			gen_ai_model          VARCHAR DEFAULT '',
			gen_ai_provider       VARCHAR DEFAULT '',
			gen_ai_input_tokens   BIGINT DEFAULT 0,
			gen_ai_output_tokens  BIGINT DEFAULT 0,
			gen_ai_total_tokens   BIGINT DEFAULT 0,
			gen_ai_cost_usd       DOUBLE DEFAULT 0,
			gen_ai_temperature    DOUBLE DEFAULT 0,
			gen_ai_max_tokens     BIGINT DEFAULT 0,
			gen_ai_input_content  VARCHAR DEFAULT '',
			gen_ai_output_content VARCHAR DEFAULT '',

			attributes STRUCT(key VARCHAR, value VARCHAR)[],

			session_id     VARCHAR DEFAULT ''

			-- No PRIMARY KEY: OLAP convention. Duplicates are rare and handled
			-- at query time (or via periodic compaction). This keeps the Appender
			-- API path fast and matches BigQuery behavior in production.
		)`,
		`CREATE INDEX IF NOT EXISTS idx_spans_project_time ON spans(project_id, start_time)`,
		`CREATE INDEX IF NOT EXISTS idx_spans_trace ON spans(trace_id)`,
		`CREATE INDEX IF NOT EXISTS idx_spans_kind ON spans(kind)`,
		`CREATE INDEX IF NOT EXISTS idx_spans_user ON spans(user_id)`,
		// Migration: add user_id column to existing tables.
		`ALTER TABLE spans ADD COLUMN IF NOT EXISTS user_id VARCHAR DEFAULT ''`,
		// Migration: add session_id column for conversation tracking.
		`ALTER TABLE spans ADD COLUMN IF NOT EXISTS session_id VARCHAR DEFAULT ''`,
		// Migration: add tenant_id for multitenant cost attribution.
		`ALTER TABLE spans ADD COLUMN IF NOT EXISTS tenant_id VARCHAR DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_spans_tenant ON spans(tenant_id)`,
		// Migration: add job_id for job-level cost attribution.
		`ALTER TABLE spans ADD COLUMN IF NOT EXISTS job_id VARCHAR DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_spans_job ON spans(job_id)`,
		// Migration: add cache token columns for prompt caching visibility.
		`ALTER TABLE spans ADD COLUMN IF NOT EXISTS gen_ai_cache_read_tokens BIGINT DEFAULT 0`,
		`ALTER TABLE spans ADD COLUMN IF NOT EXISTS gen_ai_cache_creation_tokens BIGINT DEFAULT 0`,
		// Migration: add the true prompt size and what the cache tokens cost.
		`ALTER TABLE spans ADD COLUMN IF NOT EXISTS gen_ai_prompt_tokens BIGINT DEFAULT 0`,
		`ALTER TABLE spans ADD COLUMN IF NOT EXISTS gen_ai_cache_cost_usd DOUBLE DEFAULT 0`,
		// Migration: add reasoning/thinking token count (subset of gen_ai_output_tokens).
		`ALTER TABLE spans ADD COLUMN IF NOT EXISTS gen_ai_thinking_tokens BIGINT DEFAULT 0`,
		// Sync Outbox
		`CREATE TABLE IF NOT EXISTS outbox_spans (
			span_id VARCHAR,
			payload_json VARCHAR NOT NULL,
			attempt_count INTEGER DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}

	for _, q := range queries {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("executing migration: %w", err)
		}
	}
	return nil
}

func (s *Store) IngestSpans(ctx context.Context, spans []storage.Span) error {
	if len(spans) == 0 {
		return nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("getting conn for ingest: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN TRANSACTION"); err != nil {
		return fmt.Errorf("beginning ingest transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if _, rbErr := conn.ExecContext(rollbackCtx, "ROLLBACK"); rbErr != nil {
				// If rollback fails, return driver.ErrBadConn so database/sql marks
				// the connection as broken and discards it rather than returning it to the pool.
				_ = conn.Raw(func(any) error {
					return driver.ErrBadConn
				})
			}
		}
	}()

	err = conn.Raw(func(driverConn any) error {
		duckConn, ok := driverConn.(*duckdb.Conn)
		if !ok {
			return fmt.Errorf("driverConn is not *duckdb.Conn")
		}

		appender, err := duckdb.NewAppenderFromConn(duckConn, "", "spans")
		if err != nil {
			return fmt.Errorf("creating appender: %w", err)
		}
		defer func() { _ = appender.Close() }()

		outboxAppender, err := duckdb.NewAppenderFromConn(duckConn, "", "outbox_spans")
		if err != nil {
			return fmt.Errorf("creating outbox appender: %w", err)
		}
		defer func() { _ = outboxAppender.Close() }()

		for _, span := range spans {
			genAI := span.GenAI
			if genAI == nil {
				genAI = &storage.GenAIAttributes{}
			}

			// DuckDB Appender requires []map[string]any for STRUCT columns.
			var attrs []map[string]any
			for k, v := range span.Attributes {
				attrs = append(attrs, map[string]any{"key": k, "value": v})
			}

			if err := appender.AppendRow(
				span.SpanID, span.TraceID, span.ParentSpanID,
				span.Name, int32(span.Kind), int32(span.Status), span.StatusMessage,
				span.StartTime,
				span.EndTime,
				span.Duration.Nanoseconds(),
				span.ProjectID, span.Environment, span.ServiceName,
				span.UserID,
				genAI.Model, genAI.Provider,
				genAI.InputTokens, genAI.OutputTokens, genAI.TotalTokens,
				genAI.CostUSD, genAI.Temperature, genAI.MaxTokens,
				genAI.InputContent, genAI.OutputContent,
				attrs,
				span.SessionID,
				span.TenantID,
				span.JobID,
				genAI.CacheReadTokens, genAI.CacheCreationTokens,
				genAI.PromptTokens, genAI.CacheCostUSD,
				genAI.ThinkingTokens,
			); err != nil {
				return fmt.Errorf("appending span %s: %w", span.SpanID, err)
			}

			// Also write to sync outbox
			payloadBytes, err := json.Marshal(span)
			if err != nil {
				return fmt.Errorf("marshaling span for outbox %s: %w", span.SpanID, err)
			}
			if err := outboxAppender.AppendRow(
				span.SpanID, string(payloadBytes), int32(0), time.Now(),
			); err != nil {
				return fmt.Errorf("appending to outbox %s: %w", span.SpanID, err)
			}
		}

		if err := appender.Flush(); err != nil {
			return fmt.Errorf("flushing appender: %w", err)
		}
		if err := outboxAppender.Flush(); err != nil {
			return fmt.Errorf("flushing outbox appender: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("committing ingest transaction: %w", err)
	}
	committed = true
	return nil
}

func (s *Store) GetTrace(ctx context.Context, traceID string) (*storage.Trace, error) {
	userID := storage.UserScopeFromContext(ctx)
	rows, err := s.db.QueryContext(ctx, `
		SELECT span_id, trace_id, parent_span_id, name, kind, status, status_message,
			start_time, end_time, duration_ns, project_id, environment, service_name,
			gen_ai_model, gen_ai_provider, gen_ai_input_tokens, gen_ai_output_tokens,
			gen_ai_total_tokens, gen_ai_cost_usd, gen_ai_temperature, gen_ai_max_tokens,
			gen_ai_input_content, gen_ai_output_content, attributes, user_id, session_id, tenant_id, job_id,
			gen_ai_cache_read_tokens, gen_ai_cache_creation_tokens, gen_ai_prompt_tokens, gen_ai_cache_cost_usd, gen_ai_thinking_tokens
		FROM spans WHERE trace_id = ? AND (? = '' OR user_id = ? OR user_id = '') ORDER BY start_time ASC
	`, traceID, userID, userID)
	if err != nil {
		return nil, fmt.Errorf("querying spans: %w", err)
	}
	defer func() { _ = rows.Close() }()

	spans, err := scanSpans(rows)
	if err != nil {
		return nil, err
	}
	if len(spans) == 0 {
		return nil, fmt.Errorf("trace %s: %w", traceID, storage.ErrNotFound)
	}

	return buildTrace(traceID, spans), nil
}

// buildTraceBaseFilters constructs the base SQL filter clauses and their corresponding
// arguments in strict pairs. Co-locating each clause with its arguments eliminates
// positional shift vulnerabilities when filters are added, reordered, or embedded in subqueries.
func buildTraceBaseFilters(q storage.TraceQuery) (string, []any) {
	var clauses []string
	var args []any

	// 1. Project ID: (? = '' OR project_id = ?)
	clauses = append(clauses, "(? = '' OR project_id = ?)")
	args = append(args, q.ProjectID, q.ProjectID)

	// 2. Time range: start_time >= ? AND start_time <= ?
	clauses = append(clauses, "start_time >= ? AND start_time <= ?")
	args = append(args, q.StartTime, q.EndTime)

	// 3. User scoping: (? = '' OR user_id = ?)
	clauses = append(clauses, "(? = '' OR user_id = ?)")
	args = append(args, q.UserID, q.UserID)

	// 4. Tenant isolation: (? = '' OR tenant_id = ?)
	clauses = append(clauses, "(? = '' OR tenant_id = ?)")
	args = append(args, q.TenantID, q.TenantID)

	// 5. Environment filter: (? = '' OR environment = ?)
	clauses = append(clauses, "(? = '' OR environment = ?)")
	args = append(args, q.Environment, q.Environment)

	return strings.Join(clauses, "\n\t\t\tAND "), args
}

// QueryTraces retrieves trace summaries matching query filters.
func (s *Store) QueryTraces(ctx context.Context, q storage.TraceQuery) (*storage.TraceResult, error) {
	if q.PageSize == 0 {
		q.PageSize = 50
	}

	cursor, err := storage.DecodePageCursor(q.PageToken)
	if err != nil {
		return nil, fmt.Errorf("invalid page token: %w", err)
	}

	// Allowlisted ORDER BY columns — never interpolate user input directly.
	// Keys are the proto/API names sent from the frontend.
	orderCols := map[string]string{
		"start_time":   "MIN(start_time)",
		"total_tokens": "COALESCE(SUM(gen_ai_total_tokens), 0)",
		"total_cost":   "COALESCE(SUM(gen_ai_cost_usd), 0)",
		"duration":     "(MAX(end_time) - MIN(start_time))",
		"span_count":   "COUNT(*)",
	}
	orderExpr, ok := orderCols[q.OrderBy]
	if !ok {
		orderExpr = "MIN(start_time)" // safe default
	}
	// Default to DESC (most recent first). Only go ASC when the caller
	// explicitly requests ascending order AND has named a sort column.
	dir := "DESC"
	if ok && !q.Descending {
		dir = "ASC"
	}

	// Build WHERE clause: base filters apply to all spans in aggregation,
	// span-level filters (model, provider, search, job_id) go into a
	// subquery to find matching trace_ids — this preserves sibling spans
	// (root spans, DB spans, etc.) in the aggregation.
	baseWhere, baseArgs := buildTraceBaseFilters(q)
	args := append([]any(nil), baseArgs...)

	// Span-level filters: find trace_ids that contain matching spans.
	var spanFilters []string
	var spanArgs []any
	if q.Model != "" {
		spanFilters = append(spanFilters, `gen_ai_model = ?`)
		spanArgs = append(spanArgs, q.Model)
	}
	if q.Provider != "" {
		spanFilters = append(spanFilters, `gen_ai_provider = ?`)
		spanArgs = append(spanArgs, q.Provider)
	}
	if q.Search != "" {
		spanFilters = append(spanFilters, `name LIKE '%' || ? || '%' ESCAPE '\'`)
		spanArgs = append(spanArgs, storage.EscapeLike(q.Search))
	}
	if q.JobID != "" {
		spanFilters = append(spanFilters, `job_id = ?`)
		spanArgs = append(spanArgs, q.JobID)
	}

	// If we have span-level filters, wrap them in a trace_id IN subquery
	// so the outer aggregation still sees ALL spans per trace.
	where := baseWhere
	if len(spanFilters) > 0 {
		// The subquery reuses the base filters to scope the search,
		// then adds span-level filters to find matching trace_ids.
		subWhere := baseWhere + "\n\t\t\tAND " + strings.Join(spanFilters, "\n\t\t\tAND ")
		where += "\n\t\t\tAND trace_id IN (SELECT trace_id FROM spans WHERE " + subWhere + ")"
		// Duplicate the base args for the subquery, then add span filter args.
		args = append(args, baseArgs...)
		args = append(args, spanArgs...)
	}

	// Status is an aggregate (MAX), so it requires HAVING.
	having := ""
	if q.Status != 0 {
		having = `HAVING CASE WHEN MAX(CASE WHEN status = 2 THEN 1 ELSE 0 END) > 0 THEN 2 ELSE 1 END = ?`
		args = append(args, int(q.Status))
	}

	countArgs := append([]any(nil), args...)
	var totalCount int
	countQuery := `SELECT COUNT(*) FROM (
		SELECT 1 FROM spans
		WHERE ` + where + `
		GROUP BY trace_id
		` + having + `
	) AS matching_traces`
	if err := s.db.QueryRowContext(ctx, countQuery, countArgs...).Scan(&totalCount); err != nil {
		return nil, fmt.Errorf("counting traces: %w", err)
	}

	// Cursor condition for keyset pagination.
	if cursor.ID != "" {
		cursorOp := "<" // DESC: fetch rows earlier than cursor
		if dir == "ASC" {
			cursorOp = ">" // ASC: fetch rows later than cursor
		}
		cursorHaving := fmt.Sprintf(
			`(MIN(start_time) %s ? OR (MIN(start_time) = ? AND trace_id %s ?))`,
			cursorOp, cursorOp,
		)
		if having != "" {
			having += " AND " + cursorHaving
		} else {
			having = "HAVING " + cursorHaving
		}
		args = append(args, cursor.Timestamp, cursor.Timestamp, cursor.ID)
	}

	args = append(args, q.PageSize+1)

	rows, err := s.db.QueryContext(ctx, `
		SELECT
			trace_id,
			MIN(start_time) as start_time,
			MAX(end_time) as end_time,
			COUNT(*)::INTEGER as span_count,
			SUM(CASE WHEN kind = 1 THEN 1 ELSE 0 END)::INTEGER as llm_count,
			COALESCE(SUM(gen_ai_total_tokens), 0)::BIGINT as total_tokens,
			COALESCE(SUM(gen_ai_cost_usd), 0)::DOUBLE as total_cost,
			MAX(CASE WHEN parent_span_id = '' THEN name ELSE '' END) as root_name,
			COALESCE(FIRST(gen_ai_model ORDER BY model_cost DESC) FILTER (WHERE gen_ai_model != ''), '') as primary_model,
			COALESCE(FIRST(gen_ai_provider ORDER BY provider_cost DESC) FILTER (WHERE gen_ai_provider != ''), '') as primary_provider,
			MAX(CASE WHEN status = 2 THEN 2 ELSE 0 END)::INTEGER as status,
			MAX(project_id) as project_id
		FROM (
			SELECT
				*,
				SUM(gen_ai_cost_usd) OVER (PARTITION BY trace_id, gen_ai_model) as model_cost,
				SUM(gen_ai_cost_usd) OVER (PARTITION BY trace_id, gen_ai_provider) as provider_cost
			FROM spans
			WHERE `+where+`
		)
		GROUP BY trace_id
		`+having+`
		ORDER BY `+orderExpr+` `+dir+`, trace_id `+dir+`
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("querying traces: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var traces []storage.TraceSummary
	for rows.Next() {
		var t storage.TraceSummary
		var status int
		var endTime time.Time

		err := rows.Scan(
			&t.TraceID, &t.StartTime, &endTime, &t.SpanCount, &t.LLMCallCount,
			&t.TotalTokens, &t.TotalCostUSD, &t.RootSpanName,
			&t.PrimaryModel, &t.PrimaryProvider, &status, &t.ProjectID,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning trace: %w", err)
		}

		t.Duration = endTime.Sub(t.StartTime)
		t.Status = storage.SpanStatus(status)
		traces = append(traces, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating traces: %w", err)
	}

	var nextPageToken string
	if len(traces) > q.PageSize {
		traces = traces[:q.PageSize]
		last := traces[len(traces)-1]
		nextPageToken = storage.EncodePageCursor(storage.PageCursor{
			Timestamp: last.StartTime,
			ID:        last.TraceID,
		})
	}

	return &storage.TraceResult{Traces: traces, NextPageToken: nextPageToken, TotalCount: totalCount}, nil
}

func (s *Store) SearchSpans(ctx context.Context, q storage.SpanQuery) (*storage.SpanResult, error) {
	if q.PageSize == 0 {
		q.PageSize = 50
	}

	cursor, err := storage.DecodePageCursor(q.PageToken)
	if err != nil {
		return nil, fmt.Errorf("invalid page token: %w", err)
	}

	where := `(? = '' OR project_id = ?) AND start_time >= ? AND start_time <= ?
			AND (? = 0 OR kind = ?)
			AND (? = '' OR gen_ai_model = ?)
			AND (? = '' OR name LIKE ? ESCAPE '\')
			AND (? = '' OR user_id = ?)
			AND (? = '' OR tenant_id = ?)`

	args := []any{
		q.ProjectID, q.ProjectID, q.StartTime, q.EndTime,
		int(q.Kind), int(q.Kind),
		q.Model, q.Model,
		q.NameContains, "%" + storage.EscapeLike(q.NameContains) + "%",
		q.UserID, q.UserID,
		q.TenantID, q.TenantID,
	}

	var totalCount int
	countQuery := `SELECT COUNT(*) FROM spans WHERE ` + where
	if err := s.db.QueryRowContext(ctx, countQuery, args...).Scan(&totalCount); err != nil {
		return nil, fmt.Errorf("counting spans: %w", err)
	}

	if cursor.ID != "" {
		where += ` AND (start_time < ? OR (start_time = ? AND span_id < ?))`
		args = append(args, cursor.Timestamp, cursor.Timestamp, cursor.ID)
	}

	args = append(args, q.PageSize+1)

	rows, err := s.db.QueryContext(ctx, `
		SELECT span_id, trace_id, parent_span_id, name, kind, status, status_message,
			start_time, end_time, duration_ns, project_id, environment, service_name,
			gen_ai_model, gen_ai_provider, gen_ai_input_tokens, gen_ai_output_tokens,
			gen_ai_total_tokens, gen_ai_cost_usd, gen_ai_temperature, gen_ai_max_tokens,
			gen_ai_input_content, gen_ai_output_content, attributes, user_id, session_id, tenant_id, job_id,
			gen_ai_cache_read_tokens, gen_ai_cache_creation_tokens, gen_ai_prompt_tokens, gen_ai_cache_cost_usd, gen_ai_thinking_tokens
		FROM spans
		WHERE `+where+`
		ORDER BY start_time DESC, span_id DESC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("searching spans: %w", err)
	}
	defer func() { _ = rows.Close() }()

	spans, err := scanSpans(rows)
	if err != nil {
		return nil, err
	}

	var nextPageToken string
	if len(spans) > q.PageSize {
		spans = spans[:q.PageSize]
		last := spans[len(spans)-1]
		nextPageToken = storage.EncodePageCursor(storage.PageCursor{
			Timestamp: last.StartTime,
			ID:        last.SpanID,
		})
	}

	return &storage.SpanResult{Spans: spans, NextPageToken: nextPageToken, TotalCount: totalCount}, nil
}

func (s *Store) GetUsageSummary(ctx context.Context, q storage.UsageQuery) (*storage.UsageSummary, error) {
	var summary storage.UsageSummary
	err := s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(DISTINCT trace_id)::BIGINT,
			COUNT(*)::BIGINT,
			COALESCE(SUM(CASE WHEN kind = 1 THEN 1 ELSE 0 END), 0)::BIGINT,
			COALESCE(SUM(gen_ai_input_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_output_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_cost_usd), 0)::DOUBLE,
			COALESCE(
				AVG(CASE WHEN parent_span_id = '' THEN duration_ns ELSE NULL END),
				AVG(CASE WHEN kind = ? THEN duration_ns ELSE NULL END),
				0
			)::DOUBLE / 1000000.0,
			CASE WHEN COUNT(DISTINCT trace_id) > 0
				THEN CAST(COUNT(DISTINCT CASE WHEN status = 2 THEN trace_id ELSE NULL END) AS DOUBLE) / COUNT(DISTINCT trace_id)
				ELSE 0 END,
			COALESCE(SUM(gen_ai_cache_read_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_cache_creation_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_prompt_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_cache_cost_usd), 0)::DOUBLE,
			COALESCE(SUM(gen_ai_thinking_tokens), 0)::BIGINT
		FROM spans
		WHERE (? = '' OR project_id = ?) AND start_time >= ? AND start_time <= ?
			AND (? = '' OR user_id = ?)
			AND (? = '' OR tenant_id = ?)
	`, int(storage.SpanKindLLM), q.ProjectID, q.ProjectID, q.StartTime, q.EndTime, q.UserID, q.UserID, q.TenantID, q.TenantID).Scan(
		&summary.TotalTraces, &summary.TotalSpans, &summary.TotalLLMCalls,
		&summary.TotalInputTokens, &summary.TotalOutputTokens, &summary.TotalCostUSD,
		&summary.AvgLatencyMs, &summary.ErrorRate,
		&summary.TotalCacheReadTokens, &summary.TotalCacheCreationTokens,
		&summary.TotalPromptTokens, &summary.TotalCacheCostUSD,
		&summary.TotalThinkingTokens,
	)
	if err != nil {
		return nil, fmt.Errorf("querying usage: %w", err)
	}
	return &summary, nil
}

func (s *Store) GetModelBreakdown(ctx context.Context, q storage.UsageQuery) ([]storage.ModelUsage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT gen_ai_model, gen_ai_provider,
			COUNT(*)::BIGINT,
			COALESCE(SUM(gen_ai_input_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_output_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_cost_usd), 0)::DOUBLE,
			COALESCE(AVG(duration_ns), 0)::DOUBLE / 1000000.0,
			COALESCE(SUM(gen_ai_cache_read_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_cache_creation_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_prompt_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_cache_cost_usd), 0)::DOUBLE,
			COALESCE(SUM(gen_ai_thinking_tokens), 0)::BIGINT
		FROM spans
		WHERE (? = '' OR project_id = ?) AND start_time >= ? AND start_time <= ?
			AND gen_ai_model != ''
			AND (? = '' OR user_id = ?)
			AND (? = '' OR tenant_id = ?)
		GROUP BY gen_ai_model, gen_ai_provider
		ORDER BY SUM(gen_ai_cost_usd) DESC
	`, q.ProjectID, q.ProjectID, q.StartTime, q.EndTime, q.UserID, q.UserID, q.TenantID, q.TenantID)
	if err != nil {
		return nil, fmt.Errorf("querying model breakdown: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var models []storage.ModelUsage
	for rows.Next() {
		var m storage.ModelUsage
		err := rows.Scan(&m.Model, &m.Provider, &m.CallCount,
			&m.InputTokens, &m.OutputTokens, &m.CostUSD, &m.AvgLatencyMs,
			&m.CacheReadTokens, &m.CacheCreationTokens,
			&m.PromptTokens, &m.CacheCostUSD, &m.ThinkingTokens)
		if err != nil {
			return nil, fmt.Errorf("scanning model: %w", err)
		}
		models = append(models, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating models: %w", err)
	}
	return models, nil
}

func (s *Store) GetUserLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.UserUsageSummary, error) {
	if limit <= 0 {
		limit = 20
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT user_id,
			COUNT(DISTINCT trace_id)::BIGINT,
			COALESCE(SUM(gen_ai_total_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_cost_usd), 0)::DOUBLE,
			COALESCE(
				AVG(CASE WHEN parent_span_id = '' THEN duration_ns ELSE NULL END),
				AVG(CASE WHEN kind = ? THEN duration_ns ELSE NULL END),
				0
			)::DOUBLE / 1000000.0,
			COALESCE((
				SELECT s2.gen_ai_model FROM spans s2
				WHERE s2.user_id = spans.user_id
					AND (? = '' OR s2.project_id = ?) AND s2.start_time >= ? AND s2.start_time <= ?
					AND s2.gen_ai_model != ''
				GROUP BY s2.gen_ai_model
				ORDER BY SUM(s2.gen_ai_cost_usd) DESC
				LIMIT 1
			), '') AS top_model
		FROM spans
		WHERE (? = '' OR project_id = ?) AND start_time >= ? AND start_time <= ?
			AND user_id != ''
			AND (? = '' OR tenant_id = ?)
		GROUP BY user_id
		ORDER BY SUM(gen_ai_cost_usd) DESC
		LIMIT ?
	`, int(storage.SpanKindLLM), q.ProjectID, q.ProjectID, q.StartTime, q.EndTime,
		q.ProjectID, q.ProjectID, q.StartTime, q.EndTime,
		q.TenantID, q.TenantID, limit)
	if err != nil {
		return nil, fmt.Errorf("querying user leaderboard: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var users []storage.UserUsageSummary
	for rows.Next() {
		var u storage.UserUsageSummary
		err := rows.Scan(&u.UserID, &u.CallCount, &u.TotalTokens,
			&u.CostUSD, &u.AvgLatencyMs, &u.TopModel)
		if err != nil {
			return nil, fmt.Errorf("scanning user: %w", err)
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating users: %w", err)
	}
	return users, nil
}

// GetTenantLeaderboard returns per-tenant cost aggregations ranked by cost.
func (s *Store) GetTenantLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.TenantUsageSummary, error) {
	if limit <= 0 {
		limit = 20
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT tenant_id,
			COUNT(DISTINCT trace_id)::BIGINT,
			COALESCE(SUM(gen_ai_total_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_cost_usd), 0)::DOUBLE,
			COALESCE(
				AVG(CASE WHEN parent_span_id = '' THEN duration_ns ELSE NULL END),
				AVG(CASE WHEN kind = ? THEN duration_ns ELSE NULL END),
				0
			)::DOUBLE / 1000000.0,
			COALESCE((
				SELECT s2.gen_ai_model FROM spans s2
				WHERE s2.tenant_id = spans.tenant_id
					AND (? = '' OR s2.project_id = ?) AND s2.start_time >= ? AND s2.start_time <= ?
					AND s2.gen_ai_model != ''
				GROUP BY s2.gen_ai_model
				ORDER BY SUM(s2.gen_ai_cost_usd) DESC
				LIMIT 1
			), '') AS top_model
		FROM spans
		WHERE (? = '' OR project_id = ?) AND start_time >= ? AND start_time <= ?
			AND tenant_id IS NOT NULL AND tenant_id != ''
		GROUP BY tenant_id
		ORDER BY SUM(gen_ai_cost_usd) DESC
		LIMIT ?
	`, int(storage.SpanKindLLM), q.ProjectID, q.ProjectID, q.StartTime, q.EndTime, q.ProjectID, q.ProjectID, q.StartTime, q.EndTime, limit)
	if err != nil {
		return nil, fmt.Errorf("querying tenant leaderboard: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var tenants []storage.TenantUsageSummary
	for rows.Next() {
		var t storage.TenantUsageSummary
		if err := rows.Scan(&t.TenantID, &t.CallCount, &t.TotalTokens,
			&t.CostUSD, &t.AvgLatencyMs, &t.TopModel); err != nil {
			return nil, fmt.Errorf("scanning tenant: %w", err)
		}
		tenants = append(tenants, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating tenants: %w", err)
	}
	return tenants, nil
}

func (s *Store) GetJobLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.JobUsageSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT job_id, COUNT(DISTINCT trace_id)::BIGINT,
			COALESCE(SUM(gen_ai_total_tokens), 0)::BIGINT,
			COALESCE(SUM(gen_ai_cost_usd), 0)::DOUBLE,
			COALESCE(
				AVG(CASE WHEN parent_span_id = '' THEN duration_ns ELSE NULL END),
				AVG(CASE WHEN kind = ? THEN duration_ns ELSE NULL END),
				0
			)::DOUBLE / 1000000.0,
			COALESCE((
				SELECT s2.gen_ai_model FROM spans s2
				WHERE s2.job_id = spans.job_id
					AND (? = '' OR s2.project_id = ?) AND s2.start_time >= ? AND s2.start_time <= ?
					AND s2.gen_ai_model != ''
				GROUP BY s2.gen_ai_model
				ORDER BY SUM(s2.gen_ai_cost_usd) DESC
				LIMIT 1
			), '') AS top_model
		FROM spans
		WHERE (? = '' OR project_id = ?) AND start_time >= ? AND start_time <= ?
			AND job_id IS NOT NULL AND job_id != ''
		GROUP BY job_id
		ORDER BY SUM(gen_ai_cost_usd) DESC
		LIMIT ?
	`, int(storage.SpanKindLLM), q.ProjectID, q.ProjectID, q.StartTime, q.EndTime,
		q.ProjectID, q.ProjectID, q.StartTime, q.EndTime, limit)
	if err != nil {
		return nil, fmt.Errorf("querying job leaderboard: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var jobs []storage.JobUsageSummary
	for rows.Next() {
		var j storage.JobUsageSummary
		if err := rows.Scan(&j.JobID, &j.CallCount, &j.TotalTokens, &j.CostUSD, &j.AvgLatencyMs, &j.TopModel); err != nil {
			return nil, fmt.Errorf("scanning job: %w", err)
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) Close() error {
	return s.db.Close()
}

// --- helpers ---

func scanSpans(rows *sql.Rows) ([]storage.Span, error) {
	var spans []storage.Span
	for rows.Next() {
		var span storage.Span
		var genAI storage.GenAIAttributes
		var durationNs int64
		var kind, status int
		var attrsAny any

		err := rows.Scan(
			&span.SpanID, &span.TraceID, &span.ParentSpanID,
			&span.Name, &kind, &status, &span.StatusMessage,
			&span.StartTime, &span.EndTime, &durationNs,
			&span.ProjectID, &span.Environment, &span.ServiceName,
			&genAI.Model, &genAI.Provider,
			&genAI.InputTokens, &genAI.OutputTokens, &genAI.TotalTokens,
			&genAI.CostUSD, &genAI.Temperature, &genAI.MaxTokens,
			&genAI.InputContent, &genAI.OutputContent,
			&attrsAny,
			&span.UserID,
			&span.SessionID,
			&span.TenantID,
			&span.JobID,
			&genAI.CacheReadTokens,
			&genAI.CacheCreationTokens,
			&genAI.PromptTokens,
			&genAI.CacheCostUSD,
			&genAI.ThinkingTokens,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning span: %w", err)
		}

		span.Kind = storage.SpanKind(kind)
		span.Status = storage.SpanStatus(status)
		span.Duration = time.Duration(durationNs)

		// Populate GenAI whenever any meaningful field is set — not just when
		// model is known. A span may carry token/cost data from an unrecognized
		// provider, or may report input/output counts without a total.
		if genAI.Model != "" || genAI.Provider != "" ||
			genAI.InputTokens > 0 || genAI.OutputTokens > 0 ||
			genAI.TotalTokens > 0 || genAI.CostUSD > 0 ||
			genAI.CacheReadTokens > 0 || genAI.CacheCreationTokens > 0 ||
			genAI.PromptTokens > 0 || genAI.CacheCostUSD > 0 ||
			genAI.ThinkingTokens > 0 {
			span.GenAI = &genAI
		}

		// DuckDB returns STRUCT(key, value)[] as []any containing map[string]any entries.
		if attrsAny != nil {
			if list, ok := attrsAny.([]any); ok && len(list) > 0 {
				span.Attributes = make(map[string]string, len(list))
				for _, item := range list {
					if m, ok := item.(map[string]any); ok {
						k, _ := m["key"].(string)
						v, _ := m["value"].(string)
						if k != "" {
							span.Attributes[k] = v
						}
					}
				}
			}
		}

		spans = append(spans, span)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating spans: %w", err)
	}
	return spans, nil
}

func buildTrace(traceID string, spans []storage.Span) *storage.Trace {
	trace := &storage.Trace{
		TraceID:     traceID,
		StartTime:   spans[0].StartTime,
		EndTime:     spans[0].EndTime,
		ProjectID:   spans[0].ProjectID,
		Environment: spans[0].Environment,
		SpanCount:   len(spans),
		Spans:       spans,
	}

	for _, sp := range spans {
		if sp.StartTime.Before(trace.StartTime) {
			trace.StartTime = sp.StartTime
		}
		if sp.EndTime.After(trace.EndTime) {
			trace.EndTime = sp.EndTime
		}
		if sp.ParentSpanID == "" {
			trace.RootSpanName = sp.Name
		}
		if sp.GenAI != nil {
			trace.TotalTokens += sp.GenAI.TotalTokens
			trace.TotalCostUSD += sp.GenAI.CostUSD
		}
	}
	trace.Duration = trace.EndTime.Sub(trace.StartTime)
	return trace
}

// --- SyncStore Implementation ---

func (s *Store) GetOutboxSpans(ctx context.Context, limit int) ([]storage.OutboxSpan, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT span_id, payload_json, attempt_count, created_at
		FROM outbox_spans
		ORDER BY created_at ASC
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("querying outbox: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var spans []storage.OutboxSpan
	for rows.Next() {
		var span storage.OutboxSpan
		var createdAt time.Time
		if err := rows.Scan(&span.SpanID, &span.PayloadJSON, &span.AttemptCount, &createdAt); err != nil {
			return nil, fmt.Errorf("scanning outbox span: %w", err)
		}
		span.CreatedAt = createdAt
		spans = append(spans, span)
	}
	return spans, rows.Err()
}

func (s *Store) DeleteOutboxSpans(ctx context.Context, spanIDs []string) error {
	if len(spanIDs) == 0 {
		return nil
	}

	const chunkSize = 500
	for i := 0; i < len(spanIDs); i += chunkSize {
		end := i + chunkSize
		if end > len(spanIDs) {
			end = len(spanIDs)
		}
		chunk := spanIDs[i:end]

		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		query := fmt.Sprintf("DELETE FROM outbox_spans WHERE span_id IN (%s)", placeholders)

		args := make([]any, len(chunk))
		for j, id := range chunk {
			args[j] = id
		}

		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) IncrementOutboxAttempt(ctx context.Context, spanIDs []string) error {
	if len(spanIDs) == 0 {
		return nil
	}

	const chunkSize = 500
	for i := 0; i < len(spanIDs); i += chunkSize {
		end := i + chunkSize
		if end > len(spanIDs) {
			end = len(spanIDs)
		}
		chunk := spanIDs[i:end]

		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		query := fmt.Sprintf("UPDATE outbox_spans SET attempt_count = attempt_count + 1 WHERE span_id IN (%s)", placeholders)

		args := make([]any, len(chunk))
		for j, id := range chunk {
			args[j] = id
		}

		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) PruneLocalSpans(ctx context.Context, keepCount int) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning prune transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Prune main observability table
	_, err = tx.ExecContext(ctx, `
		DELETE FROM spans
		WHERE span_id NOT IN (
			SELECT span_id FROM spans ORDER BY start_time DESC LIMIT ?
		)`, keepCount)
	if err != nil {
		return fmt.Errorf("pruning spans: %w", err)
	}

	// Prune offline sync outbox queue
	_, err = tx.ExecContext(ctx, `
		DELETE FROM outbox_spans
		WHERE span_id NOT IN (
			SELECT span_id FROM outbox_spans ORDER BY created_at DESC LIMIT ?
		)`, keepCount)
	if err != nil {
		return fmt.Errorf("pruning outbox_spans: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing prune transaction: %w", err)
	}
	return nil
}
