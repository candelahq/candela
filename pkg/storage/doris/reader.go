package doris

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/candelahq/candela/pkg/storage"
)

// ReaderConfig configures the Apache Doris MySQL-protocol (:9030) SpanReader.
type ReaderConfig struct {
	DSN          string `yaml:"dsn"`
	Database     string `yaml:"database"` // default: "candela"
	Table        string `yaml:"table"`    // default: "llm_spans"
	MaxOpenConns int    `yaml:"max_open_conns"`
	MaxIdleConns int    `yaml:"max_idle_conns"`
}

// Reader implements storage.SpanReader backed by Apache Doris over MySQL (:9030).
type Reader struct {
	db       *sql.DB
	tableRef string
}

var _ storage.SpanReader = (*Reader)(nil)

// NewReader opens a MySQL-protocol connection pool to Apache Doris FE (:9030).
func NewReader(cfg ReaderConfig) (*Reader, error) {
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, fmt.Errorf("doris reader: dsn is required")
	}
	tableRef, err := sanitizeTableRef(cfg.Database, cfg.Table)
	if err != nil {
		return nil, err
	}

	dsn, err := formatReaderDSN(cfg.DSN)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("doris reader: opening mysql connection: %w", err)
	}
	if cfg.MaxOpenConns <= 0 {
		cfg.MaxOpenConns = 10
	}
	if cfg.MaxIdleConns <= 0 {
		cfg.MaxIdleConns = 5
	}
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(5 * time.Minute)

	return &Reader{db: db, tableRef: tableRef}, nil
}

// formatReaderDSN normalizes MySQL DSN options required by Apache Doris FE (:9030),
// enabling client-side parameter interpolation because Doris FE rejects analytical
// prepared statements with parameterized LIMIT clauses under COM_STMT_PREPARE.
func formatReaderDSN(rawDSN string) (string, error) {
	mysqlCfg, err := mysql.ParseDSN(rawDSN)
	if err != nil {
		return "", fmt.Errorf("doris reader: invalid dsn: %w", err)
	}
	mysqlCfg.ParseTime = true
	mysqlCfg.Loc = time.UTC
	mysqlCfg.InterpolateParams = true
	return mysqlCfg.FormatDSN(), nil
}
func NewReaderWithDB(db *sql.DB, database, table string) (*Reader, error) {
	if db == nil {
		return nil, fmt.Errorf("doris reader: db is nil")
	}
	tableRef, err := sanitizeTableRef(database, table)
	if err != nil {
		return nil, err
	}
	return &Reader{db: db, tableRef: tableRef}, nil
}

const dorisSelectSpanCols = `
	span_id, trace_id, parent_span_id, name, kind, status, status_message,
	start_time, end_time, duration_ms, project_id, environment, service_name,
	user_id, session_id, tenant_id, job_id, trace_group,
	model, provider, input_tokens, output_tokens, total_tokens,
	prompt_tokens, cache_read_tokens, cache_creation_tokens, thinking_tokens,
	cost_usd, cache_cost_usd, input_rate, output_rate, discount_percent, global_discount,
	labels, attributes
`

func parseDorisMap(raw sql.NullString) map[string]string {
	if !raw.Valid || raw.String == "" || raw.String == "{}" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw.String), &m); err != nil {
		return nil
	}
	return scrubMap(m)
}

func scanDorisSpans(rows *sql.Rows) ([]storage.Span, error) {
	var spans []storage.Span
	for rows.Next() {
		var (
			sp                   storage.Span
			genAI                storage.GenAIAttributes
			kindRaw, statusRaw   sql.NullString
			durMs                int64
			labelsRaw, attrsRaw  sql.NullString
			parentID, statusMsg  sql.NullString
			projID, env, svcName sql.NullString
			uid, sid, tid, jid   sql.NullString
			tgroup               sql.NullString
			model, prov          sql.NullString
		)
		err := rows.Scan(
			&sp.SpanID, &sp.TraceID, &parentID, &sp.Name, &kindRaw, &statusRaw, &statusMsg,
			&sp.StartTime, &sp.EndTime, &durMs, &projID, &env, &svcName,
			&uid, &sid, &tid, &jid, &tgroup,
			&model, &prov, &genAI.InputTokens, &genAI.OutputTokens, &genAI.TotalTokens,
			&genAI.PromptTokens, &genAI.CacheReadTokens, &genAI.CacheCreationTokens, &genAI.ThinkingTokens,
			&genAI.CostUSD, &genAI.CacheCostUSD, &genAI.InputRate, &genAI.OutputRate, &genAI.DiscountPercent, &genAI.GlobalDiscount,
			&labelsRaw, &attrsRaw,
		)
		if err != nil {
			return nil, fmt.Errorf("doris: scanning span: %w", err)
		}
		sp.ParentSpanID = parentID.String
		sp.StatusMessage = statusMsg.String
		sp.ProjectID = projID.String
		sp.Environment = env.String
		sp.ServiceName = svcName.String
		sp.UserID = uid.String
		sp.SessionID = sid.String
		sp.TenantID = tid.String
		sp.JobID = jid.String
		sp.TraceGroup = tgroup.String
		sp.Kind = parseKindValue(kindRaw.String)
		sp.Status = parseStatusString(statusRaw.String)
		sp.StartTime = sp.StartTime.UTC()
		sp.EndTime = sp.EndTime.UTC()
		sp.Duration = time.Duration(durMs) * time.Millisecond

		genAI.Model = model.String
		genAI.Provider = prov.String
		if genAI.Model != "" || genAI.Provider != "" ||
			genAI.InputTokens > 0 || genAI.OutputTokens > 0 ||
			genAI.TotalTokens > 0 || genAI.CostUSD > 0 ||
			genAI.CacheReadTokens > 0 || genAI.CacheCreationTokens > 0 ||
			genAI.PromptTokens > 0 || genAI.CacheCostUSD > 0 ||
			genAI.ThinkingTokens > 0 {
			sp.GenAI = &genAI
		}

		sp.Labels = parseDorisMap(labelsRaw)
		sp.Attributes = parseDorisMap(attrsRaw)
		spans = append(spans, sp)
	}
	return spans, rows.Err()
}

func buildTrace(traceID string, spans []storage.Span) *storage.Trace {
	tr := &storage.Trace{
		TraceID:     traceID,
		StartTime:   spans[0].StartTime,
		EndTime:     spans[0].EndTime,
		ProjectID:   spans[0].ProjectID,
		Environment: spans[0].Environment,
		SpanCount:   len(spans),
		Spans:       spans,
		UserID:      spans[0].UserID,
		SessionID:   spans[0].SessionID,
		TenantID:    spans[0].TenantID,
		JobID:       spans[0].JobID,
		TraceGroup:  spans[0].TraceGroup,
	}
	for _, sp := range spans {
		if sp.StartTime.Before(tr.StartTime) {
			tr.StartTime = sp.StartTime
		}
		if sp.EndTime.After(tr.EndTime) {
			tr.EndTime = sp.EndTime
		}
		if sp.ParentSpanID == "" {
			tr.RootSpanName = sp.Name
		}
		if sp.GenAI != nil {
			tr.TotalTokens += sp.GenAI.TotalTokens
			tr.TotalCostUSD += sp.GenAI.CostUSD
		}
	}
	tr.Duration = tr.EndTime.Sub(tr.StartTime)
	return tr
}

func (r *Reader) GetTrace(ctx context.Context, traceID string) (*storage.Trace, error) {
	userID := storage.UserScopeFromContext(ctx)
	query := fmt.Sprintf(`
		SELECT %s
		FROM %s
		WHERE trace_id = ? AND (? = '' OR user_id = ? OR user_id = '')
		ORDER BY start_time ASC, span_id ASC
	`, dorisSelectSpanCols, r.tableRef)

	rows, err := r.db.QueryContext(ctx, query, traceID, userID, userID)
	if err != nil {
		return nil, fmt.Errorf("doris: getting trace: %w", err)
	}
	defer func() { _ = rows.Close() }()

	spans, err := scanDorisSpans(rows)
	if err != nil {
		return nil, err
	}
	if len(spans) == 0 {
		return nil, fmt.Errorf("trace %s: %w", traceID, storage.ErrNotFound)
	}
	return buildTrace(traceID, spans), nil
}

func buildDorisTraceBaseFilters(q storage.TraceQuery, alias string) (string, []any) {
	clauses := []string{
		alias + "start_time >= ? AND " + alias + "start_time <= ?",
	}
	args := []any{q.StartTime.UTC(), q.EndTime.UTC()}

	if q.ProjectID != "" {
		clauses = append(clauses, alias+"project_id = ?")
		args = append(args, q.ProjectID)
	}
	if q.UserID != "" {
		clauses = append(clauses, alias+"user_id = ?")
		args = append(args, q.UserID)
	}
	if q.TenantID != "" {
		clauses = append(clauses, alias+"tenant_id = ?")
		args = append(args, q.TenantID)
	}
	if q.Environment != "" {
		clauses = append(clauses, alias+"environment = ?")
		args = append(args, q.Environment)
	}
	return strings.Join(clauses, " AND "), args
}

func buildDorisTraceWhere(q storage.TraceQuery, tableRef, alias string) (string, []any) {
	baseWhere, baseArgs := buildDorisTraceBaseFilters(q, alias)
	innerBaseWhere, innerBaseArgs := buildDorisTraceBaseFilters(q, "")

	var spanFilters []string
	var spanArgs []any
	if q.Model != "" {
		spanFilters = append(spanFilters, "model = ?")
		spanArgs = append(spanArgs, q.Model)
	}
	if q.Provider != "" {
		spanFilters = append(spanFilters, "provider = ?")
		spanArgs = append(spanArgs, q.Provider)
	}
	if q.Search != "" {
		spanFilters = append(spanFilters, `name LIKE CONCAT('%', ?, '%')`)
		spanArgs = append(spanArgs, storage.EscapeLike(q.Search))
	}
	if q.JobID != "" {
		spanFilters = append(spanFilters, "job_id = ?")
		spanArgs = append(spanArgs, q.JobID)
	}
	if q.TraceGroup != "" {
		spanFilters = append(spanFilters, "trace_group = ?")
		spanArgs = append(spanArgs, q.TraceGroup)
	}

	where := baseWhere
	whereArgs := append([]any{}, baseArgs...)
	if len(spanFilters) > 0 {
		where += " AND " + alias + "trace_id IN (SELECT trace_id FROM " + tableRef + " WHERE " + innerBaseWhere + " AND " + strings.Join(spanFilters, " AND ") + ")"
		whereArgs = append(whereArgs, innerBaseArgs...)
		whereArgs = append(whereArgs, spanArgs...)
	}
	return where, whereArgs
}

func (r *Reader) QueryTraces(ctx context.Context, q storage.TraceQuery) (*storage.TraceResult, error) {
	if q.PageSize <= 0 {
		q.PageSize = 50
	}
	cursor, err := storage.DecodePageCursor(q.PageToken)
	if err != nil {
		return nil, fmt.Errorf("invalid page token: %w", err)
	}

	orderCols := map[string]string{
		"start_time":   "MIN(s.start_time)",
		"total_tokens": "COALESCE(SUM(s.total_tokens), 0)",
		"total_cost":   "COALESCE(SUM(s.cost_usd), 0)",
		"duration":     "MICROSECONDS_DIFF(MAX(s.end_time), MIN(s.start_time))",
		"span_count":   "COUNT(*)",
	}
	sortKey := q.OrderBy
	orderExpr, ok := orderCols[sortKey]
	if !ok {
		sortKey = "start_time"
		orderExpr = orderCols["start_time"]
	}
	dir := "DESC"
	if ok && !q.Descending {
		dir = "ASC"
	}

	cteWhere, cteArgs := buildDorisTraceWhere(q, r.tableRef, "")
	outerWhere, outerArgs := buildDorisTraceWhere(q, r.tableRef, "s.")

	var havingClauses []string
	var havingArgs []any
	if q.Status != 0 {
		havingClauses = append(havingClauses, "CASE WHEN MAX(CASE WHEN s.status IN ('ERROR', '2') THEN 1 ELSE 0 END) > 0 THEN 2 ELSE 1 END = ?")
		havingArgs = append(havingArgs, int(q.Status))
	}

	// Count matching traces before applying cursor.
	countSQL := fmt.Sprintf(`SELECT COUNT(*) FROM (SELECT 1 FROM %s s WHERE %s GROUP BY s.trace_id`, r.tableRef, outerWhere)
	countArgs := append([]any{}, outerArgs...)
	if len(havingClauses) > 0 {
		countSQL += " HAVING " + strings.Join(havingClauses, " AND ")
		countArgs = append(countArgs, havingArgs...)
	}
	countSQL += `) AS matching_traces`
	var totalCount int
	if err := r.db.QueryRowContext(ctx, countSQL, countArgs...).Scan(&totalCount); err != nil {
		return nil, fmt.Errorf("doris: counting traces: %w", err)
	}

	if cursor.ID != "" {
		op := "<"
		if dir == "ASC" {
			op = ">"
		}
		switch sortKey {
		case "total_cost":
			if cursor.SortFloat != nil && !math.IsNaN(*cursor.SortFloat) && !math.IsInf(*cursor.SortFloat, 0) {
				havingClauses = append(havingClauses, fmt.Sprintf("(%s %s ? OR (%s = ? AND s.trace_id %s ?))", orderExpr, op, orderExpr, op))
				havingArgs = append(havingArgs, *cursor.SortFloat, *cursor.SortFloat, cursor.ID)
			} else {
				havingClauses = append(havingClauses, fmt.Sprintf("(MIN(s.start_time) %s ? OR (MIN(s.start_time) = ? AND s.trace_id %s ?))", op, op))
				havingArgs = append(havingArgs, cursor.Timestamp.UTC(), cursor.Timestamp.UTC(), cursor.ID)
			}
		case "total_tokens", "span_count", "duration":
			if cursor.SortInt != nil {
				havingClauses = append(havingClauses, fmt.Sprintf("(%s %s ? OR (%s = ? AND s.trace_id %s ?))", orderExpr, op, orderExpr, op))
				havingArgs = append(havingArgs, *cursor.SortInt, *cursor.SortInt, cursor.ID)
			} else {
				havingClauses = append(havingClauses, fmt.Sprintf("(MIN(s.start_time) %s ? OR (MIN(s.start_time) = ? AND s.trace_id %s ?))", op, op))
				havingArgs = append(havingArgs, cursor.Timestamp.UTC(), cursor.Timestamp.UTC(), cursor.ID)
			}
		default:
			havingClauses = append(havingClauses, fmt.Sprintf("(MIN(s.start_time) %s ? OR (MIN(s.start_time) = ? AND s.trace_id %s ?))", op, op))
			havingArgs = append(havingArgs, cursor.Timestamp.UTC(), cursor.Timestamp.UTC(), cursor.ID)
		}
	}

	having := ""
	if len(havingClauses) > 0 {
		having = "HAVING " + strings.Join(havingClauses, " AND ")
	}

	query := fmt.Sprintf(`
		WITH primary_models AS (
			SELECT trace_id, model, provider,
				ROW_NUMBER() OVER (PARTITION BY trace_id ORDER BY SUM(cost_usd) DESC) AS rn
			FROM %s
			WHERE %s AND model != ''
			GROUP BY trace_id, model, provider
		)
		SELECT
			s.trace_id,
			MIN(s.start_time) AS start_time,
			MAX(s.end_time) AS end_time,
			COUNT(*) AS span_count,
			COALESCE(SUM(CASE WHEN CAST(s.kind AS CHAR) IN ('1', 'LLM', 'SPAN_KIND_LLM') THEN 1 ELSE 0 END), 0) AS llm_count,
			COALESCE(SUM(s.total_tokens), 0) AS total_tokens,
			COALESCE(SUM(s.cost_usd), 0) AS total_cost,
			MAX(CASE WHEN s.parent_span_id = '' THEN s.name ELSE '' END) AS root_name,
			COALESCE(MAX(pm.model), '') AS primary_model,
			COALESCE(MAX(pm.provider), '') AS primary_provider,
			MAX(CASE WHEN s.status IN ('ERROR', '2') THEN 2 ELSE 0 END) AS status,
			COALESCE(MAX(s.user_id), '') AS user_id,
			COALESCE(MAX(s.tenant_id), '') AS tenant_id,
			COALESCE(MAX(s.job_id), '') AS job_id
		FROM %s s
		LEFT JOIN primary_models pm ON pm.trace_id = s.trace_id AND pm.rn = 1
		WHERE %s
		GROUP BY s.trace_id
		%s
		ORDER BY %s %s, s.trace_id %s
		LIMIT %d
	`, r.tableRef, cteWhere, r.tableRef, outerWhere, having, orderExpr, dir, dir, q.PageSize+1)

	args := make([]any, 0, len(cteArgs)+len(outerArgs)+len(havingArgs))
	args = append(args, cteArgs...)
	args = append(args, outerArgs...)
	args = append(args, havingArgs...)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("doris: querying traces: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var traces []storage.TraceSummary
	for rows.Next() {
		var (
			t          storage.TraceSummary
			start, end time.Time
			status     int
		)
		if err := rows.Scan(
			&t.TraceID, &start, &end, &t.SpanCount, &t.LLMCallCount,
			&t.TotalTokens, &t.TotalCostUSD, &t.RootSpanName,
			&t.PrimaryModel, &t.PrimaryProvider, &status,
			&t.UserID, &t.TenantID, &t.JobID,
		); err != nil {
			return nil, fmt.Errorf("doris: scanning trace summary: %w", err)
		}
		t.StartTime = start.UTC()
		t.Duration = end.Sub(start)
		t.Status = storage.SpanStatus(status)
		t.ProjectID = q.ProjectID
		traces = append(traces, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("doris: iterating traces: %w", err)
	}

	var nextPageToken string
	if len(traces) > q.PageSize {
		traces = traces[:q.PageSize]
		last := traces[len(traces)-1]
		nextCursor := storage.PageCursor{
			Timestamp: last.StartTime,
			ID:        last.TraceID,
		}
		switch sortKey {
		case "total_cost":
			v := last.TotalCostUSD
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				nextCursor.SortFloat = &v
			}
		case "duration":
			v := last.Duration.Microseconds()
			nextCursor.SortInt = &v
		case "total_tokens":
			v := last.TotalTokens
			nextCursor.SortInt = &v
		case "span_count":
			v := int64(last.SpanCount)
			nextCursor.SortInt = &v
		}
		nextPageToken = storage.EncodePageCursor(nextCursor)
	}

	return &storage.TraceResult{Traces: traces, NextPageToken: nextPageToken, TotalCount: totalCount}, nil
}

func (r *Reader) SearchSpans(ctx context.Context, q storage.SpanQuery) (*storage.SpanResult, error) {
	if q.PageSize <= 0 {
		q.PageSize = 50
	}
	cursor, err := storage.DecodePageCursor(q.PageToken)
	if err != nil {
		return nil, fmt.Errorf("invalid page token: %w", err)
	}

	clauses := []string{"start_time >= ? AND start_time <= ?"}
	args := []any{q.StartTime.UTC(), q.EndTime.UTC()}

	if q.ProjectID != "" {
		clauses = append(clauses, "project_id = ?")
		args = append(args, q.ProjectID)
	}
	if q.Kind != 0 {
		clauses = append(clauses, "CAST(kind AS CHAR) IN (?, ?)")
		args = append(args, formatKindString(q.Kind), strconv.Itoa(int(q.Kind)))
	}
	if q.Model != "" {
		clauses = append(clauses, "model = ?")
		args = append(args, q.Model)
	}
	if q.NameContains != "" {
		clauses = append(clauses, `name LIKE CONCAT('%', ?, '%')`)
		args = append(args, storage.EscapeLike(q.NameContains))
	}
	if q.UserID != "" {
		clauses = append(clauses, "user_id = ?")
		args = append(args, q.UserID)
	}
	if q.TenantID != "" {
		clauses = append(clauses, "tenant_id = ?")
		args = append(args, q.TenantID)
	}
	if q.JobID != "" {
		clauses = append(clauses, "job_id = ?")
		args = append(args, q.JobID)
	}
	if q.TraceGroup != "" {
		clauses = append(clauses, "trace_group = ?")
		args = append(args, q.TraceGroup)
	}

	var totalCount int
	countSQL := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s`, r.tableRef, strings.Join(clauses, " AND "))
	if err := r.db.QueryRowContext(ctx, countSQL, args...).Scan(&totalCount); err != nil {
		return nil, fmt.Errorf("doris: counting spans: %w", err)
	}

	if cursor.ID != "" {
		clauses = append(clauses, "(start_time < ? OR (start_time = ? AND span_id < ?))")
		args = append(args, cursor.Timestamp.UTC(), cursor.Timestamp.UTC(), cursor.ID)
	}

	query := fmt.Sprintf(`
		SELECT %s
		FROM %s
		WHERE %s
		ORDER BY start_time DESC, span_id DESC
		LIMIT %d
	`, dorisSelectSpanCols, r.tableRef, strings.Join(clauses, " AND "), q.PageSize+1)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("doris: searching spans: %w", err)
	}
	defer func() { _ = rows.Close() }()

	spans, err := scanDorisSpans(rows)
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

func buildDorisUsageFilters(q storage.UsageQuery) (string, []any) {
	clauses := []string{"start_time >= ? AND start_time <= ?"}
	args := []any{q.StartTime.UTC(), q.EndTime.UTC()}
	if q.ProjectID != "" {
		clauses = append(clauses, "project_id = ?")
		args = append(args, q.ProjectID)
	}
	if q.Environment != "" {
		clauses = append(clauses, "environment = ?")
		args = append(args, q.Environment)
	}
	if q.UserID != "" {
		clauses = append(clauses, "user_id = ?")
		args = append(args, q.UserID)
	}
	if q.TenantID != "" {
		clauses = append(clauses, "tenant_id = ?")
		args = append(args, q.TenantID)
	}
	return strings.Join(clauses, " AND "), args
}

func (r *Reader) GetUsageSummary(ctx context.Context, q storage.UsageQuery) (*storage.UsageSummary, error) {
	where, args := buildDorisUsageFilters(q)
	query := fmt.Sprintf(`
		SELECT
			COUNT(DISTINCT trace_id),
			COUNT(*),
			COALESCE(SUM(CASE WHEN CAST(kind AS CHAR) IN ('1', 'LLM', 'SPAN_KIND_LLM') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(cost_usd), 0),
			COALESCE(
				AVG(CASE WHEN parent_span_id = '' THEN duration_ms ELSE NULL END),
				AVG(CASE WHEN CAST(kind AS CHAR) IN ('1', 'LLM', 'SPAN_KIND_LLM') THEN duration_ms ELSE NULL END),
				0
			),
			CASE WHEN COUNT(DISTINCT trace_id) > 0
				THEN CAST(COUNT(DISTINCT CASE WHEN status IN ('ERROR', '2') THEN trace_id ELSE NULL END) AS DOUBLE) / COUNT(DISTINCT trace_id)
				ELSE 0 END,
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_creation_tokens), 0),
			COALESCE(SUM(prompt_tokens), 0),
			COALESCE(SUM(cache_cost_usd), 0),
			COALESCE(SUM(thinking_tokens), 0)
		FROM %s
		WHERE %s
	`, r.tableRef, where)

	var summary storage.UsageSummary
	err := r.db.QueryRowContext(ctx, query, args...).Scan(
		&summary.TotalTraces, &summary.TotalSpans, &summary.TotalLLMCalls,
		&summary.TotalInputTokens, &summary.TotalOutputTokens, &summary.TotalCostUSD,
		&summary.AvgLatencyMs, &summary.ErrorRate,
		&summary.TotalCacheReadTokens, &summary.TotalCacheCreationTokens,
		&summary.TotalPromptTokens, &summary.TotalCacheCostUSD,
		&summary.TotalThinkingTokens,
	)
	if err != nil {
		return nil, fmt.Errorf("doris: querying usage summary: %w", err)
	}
	return &summary, nil
}

func (r *Reader) GetModelBreakdown(ctx context.Context, q storage.UsageQuery) ([]storage.ModelUsage, error) {
	where, args := buildDorisUsageFilters(q)
	query := fmt.Sprintf(`
		SELECT
			model,
			provider,
			COUNT(*),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(cost_usd), 0),
			COALESCE(AVG(duration_ms), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_creation_tokens), 0),
			COALESCE(SUM(prompt_tokens), 0),
			COALESCE(SUM(cache_cost_usd), 0),
			COALESCE(SUM(thinking_tokens), 0)
		FROM %s
		WHERE %s AND model != ''
		GROUP BY model, provider
		ORDER BY SUM(cost_usd) DESC
	`, r.tableRef, where)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("doris: querying model breakdown: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var models []storage.ModelUsage
	for rows.Next() {
		var m storage.ModelUsage
		if err := rows.Scan(
			&m.Model, &m.Provider, &m.CallCount,
			&m.InputTokens, &m.OutputTokens, &m.CostUSD, &m.AvgLatencyMs,
			&m.CacheReadTokens, &m.CacheCreationTokens,
			&m.PromptTokens, &m.CacheCostUSD, &m.ThinkingTokens,
		); err != nil {
			return nil, fmt.Errorf("doris: scanning model breakdown: %w", err)
		}
		models = append(models, m)
	}
	return models, rows.Err()
}

type dorisLeaderboardRow struct {
	id           string
	callCount    int64
	totalTokens  int64
	costUSD      float64
	avgLatencyMs float64
	topModel     string
}

func (r *Reader) queryLeaderboard(ctx context.Context, q storage.UsageQuery, limit int, groupCol string) ([]dorisLeaderboardRow, error) {
	if limit <= 0 {
		limit = 20
	}
	where, whereArgs := buildDorisUsageFilters(q)
	query := fmt.Sprintf(`
		WITH top_models AS (
			SELECT %s AS grp_id, model,
				ROW_NUMBER() OVER (PARTITION BY %s ORDER BY SUM(cost_usd) DESC) AS rn
			FROM %s
			WHERE %s AND %s != '' AND model != ''
			GROUP BY %s, model
		)
		SELECT
			s.%s,
			COUNT(DISTINCT s.trace_id),
			COALESCE(SUM(s.total_tokens), 0),
			COALESCE(SUM(s.cost_usd), 0),
			COALESCE(
				AVG(CASE WHEN s.parent_span_id = '' THEN s.duration_ms ELSE NULL END),
				AVG(CASE WHEN CAST(s.kind AS CHAR) IN ('1', 'LLM', 'SPAN_KIND_LLM') THEN s.duration_ms ELSE NULL END),
				0
			),
			COALESCE(MAX(tm.model), '')
		FROM %s s
		LEFT JOIN top_models tm ON tm.grp_id = s.%s AND tm.rn = 1
		WHERE %s AND s.%s != ''
		GROUP BY s.%s
		ORDER BY SUM(s.cost_usd) DESC, s.%s ASC
		LIMIT %d
	`, groupCol, groupCol, r.tableRef, where, groupCol, groupCol, groupCol, r.tableRef, groupCol, where, groupCol, groupCol, groupCol, limit)

	args := make([]any, 0, len(whereArgs)*2)
	args = append(args, whereArgs...)
	args = append(args, whereArgs...)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []dorisLeaderboardRow
	for rows.Next() {
		var row dorisLeaderboardRow
		if err := rows.Scan(&row.id, &row.callCount, &row.totalTokens, &row.costUSD, &row.avgLatencyMs, &row.topModel); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (r *Reader) GetUserLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.UserUsageSummary, error) {
	rows, err := r.queryLeaderboard(ctx, q, limit, "user_id")
	if err != nil {
		return nil, fmt.Errorf("doris: querying user leaderboard: %w", err)
	}
	out := make([]storage.UserUsageSummary, len(rows))
	for i, row := range rows {
		out[i] = storage.UserUsageSummary{
			UserID:       row.id,
			CallCount:    row.callCount,
			TotalTokens:  row.totalTokens,
			CostUSD:      row.costUSD,
			AvgLatencyMs: row.avgLatencyMs,
			TopModel:     row.topModel,
		}
	}
	return out, nil
}

func (r *Reader) GetTenantLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.TenantUsageSummary, error) {
	rows, err := r.queryLeaderboard(ctx, q, limit, "tenant_id")
	if err != nil {
		return nil, fmt.Errorf("doris: querying tenant leaderboard: %w", err)
	}
	out := make([]storage.TenantUsageSummary, len(rows))
	for i, row := range rows {
		out[i] = storage.TenantUsageSummary{
			TenantID:     row.id,
			CallCount:    row.callCount,
			TotalTokens:  row.totalTokens,
			CostUSD:      row.costUSD,
			AvgLatencyMs: row.avgLatencyMs,
			TopModel:     row.topModel,
		}
	}
	return out, nil
}

func (r *Reader) GetJobLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.JobUsageSummary, error) {
	rows, err := r.queryLeaderboard(ctx, q, limit, "job_id")
	if err != nil {
		return nil, fmt.Errorf("doris: querying job leaderboard: %w", err)
	}
	out := make([]storage.JobUsageSummary, len(rows))
	for i, row := range rows {
		out[i] = storage.JobUsageSummary{
			JobID:        row.id,
			CallCount:    row.callCount,
			TotalTokens:  row.totalTokens,
			CostUSD:      row.costUSD,
			AvgLatencyMs: row.avgLatencyMs,
			TopModel:     row.topModel,
		}
	}
	return out, nil
}

func (r *Reader) Ping(ctx context.Context) error {
	return r.db.PingContext(ctx)
}

func (r *Reader) Close() error {
	return r.db.Close()
}
