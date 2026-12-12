package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/candelahq/candela/pkg/storage"
)

var (
	_ storage.SpanWriter = (*Store)(nil)
	_ storage.SpanReader = (*Store)(nil)
	_ storage.TraceStore = (*Store)(nil)
)

var spanCopyColumns = []string{
	"span_id", "trace_id", "parent_span_id", "name", "kind", "status", "status_message",
	"start_time", "end_time", "duration_ns", "project_id", "environment", "service_name",
	"gen_ai_model", "gen_ai_provider", "gen_ai_input_tokens", "gen_ai_output_tokens",
	"gen_ai_total_tokens", "gen_ai_cost_usd", "gen_ai_temperature", "gen_ai_max_tokens",
	"gen_ai_input_content", "gen_ai_output_content", "gen_ai_reasoning_content",
	"gen_ai_cache_read_tokens", "gen_ai_cache_creation_tokens", "gen_ai_prompt_tokens",
	"gen_ai_cache_cost_usd", "gen_ai_thinking_tokens",
	"gen_ai_input_rate", "gen_ai_output_rate", "gen_ai_discount_percent", "gen_ai_global_discount",
	"attributes", "labels", "user_id", "session_id", "tenant_id", "job_id", "trace_group",
}

const selectSpanColumns = `
	span_id, trace_id, parent_span_id, name, kind, status, status_message,
	start_time, end_time, duration_ns, project_id, environment, service_name,
	gen_ai_model, gen_ai_provider, gen_ai_input_tokens, gen_ai_output_tokens,
	gen_ai_total_tokens, gen_ai_cost_usd, gen_ai_temperature, gen_ai_max_tokens,
	gen_ai_input_content, gen_ai_output_content, gen_ai_reasoning_content,
	gen_ai_cache_read_tokens, gen_ai_cache_creation_tokens, gen_ai_prompt_tokens,
	gen_ai_cache_cost_usd, gen_ai_thinking_tokens,
	gen_ai_input_rate, gen_ai_output_rate, gen_ai_discount_percent, gen_ai_global_discount,
	attributes, labels, user_id, session_id, tenant_id, job_id, trace_group
`

type pgArgBuilder struct {
	args []any
}

func (b *pgArgBuilder) add(v any) string {
	b.args = append(b.args, v)
	return fmt.Sprintf("$%d", len(b.args))
}

func marshalMapJSON(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func sanitizeFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func isPHIAttrKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	switch lk {
	case "gen_ai.prompt",
		"gen_ai.completion",
		"gen_ai.input.messages",
		"gen_ai.output.messages",
		"gen_ai.reasoning",
		"gen_ai.content",
		"input",
		"output",
		"prompt",
		"completion",
		"input_content",
		"output_content",
		"reasoning_content":
		return true
	}
	for _, prefix := range []string{
		"gen_ai.prompt.",
		"gen_ai.prompt_",
		"gen_ai.completion.",
		"gen_ai.completion_",
		"input.",
		"output.",
		"prompt.",
		"prompt_",
		"completion.",
		"completion_",
	} {
		if strings.HasPrefix(lk, prefix) {
			return true
		}
	}
	return false
}

func stripPHIMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return m
	}
	var out map[string]string
	for k, v := range m {
		if isPHIAttrKey(k) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(m))
		}
		out[k] = v
	}
	return out
}

// IngestSpans writes a batch of spans using pgx.CopyFrom after ensuring the
// corresponding daily partitions exist.
func (s *Store) IngestSpans(ctx context.Context, spans []storage.Span) error {
	if len(spans) == 0 {
		return nil
	}

	now := time.Now().UTC()
	startTimes := make([]time.Time, len(spans))
	for i, sp := range spans {
		st := sp.StartTime.UTC()
		if st.IsZero() {
			st = now
		}
		startTimes[i] = st
	}
	if err := s.ensurePartitionForDates(ctx, startTimes); err != nil {
		return err
	}

	_, err := s.pool.CopyFrom(
		ctx,
		pgx.Identifier{"spans"},
		spanCopyColumns,
		pgx.CopyFromSlice(len(spans), func(i int) ([]any, error) {
			sp := spans[i]
			genAI := sp.GenAI
			if genAI == nil {
				genAI = &storage.GenAIAttributes{}
			}
			st := startTimes[i]
			et := sp.EndTime.UTC()
			if et.IsZero() {
				et = st
			}
			var inContent, outContent, reasonContent string
			attrs := sp.Attributes
			labels := sp.Labels
			if s.includePhi {
				inContent = genAI.InputContent
				outContent = genAI.OutputContent
				reasonContent = genAI.ReasoningContent
			} else {
				attrs = stripPHIMap(attrs)
				labels = stripPHIMap(labels)
			}
			return []any{
				sp.SpanID, sp.TraceID, sp.ParentSpanID, sp.Name, int(sp.Kind), int(sp.Status), sp.StatusMessage,
				st, et, sp.Duration.Nanoseconds(), sp.ProjectID, sp.Environment, sp.ServiceName,
				genAI.Model, genAI.Provider, genAI.InputTokens, genAI.OutputTokens,
				genAI.TotalTokens, sanitizeFloat(genAI.CostUSD), sanitizeFloat(genAI.Temperature), genAI.MaxTokens,
				inContent, outContent, reasonContent,
				genAI.CacheReadTokens, genAI.CacheCreationTokens, genAI.PromptTokens,
				sanitizeFloat(genAI.CacheCostUSD), genAI.ThinkingTokens,
				sanitizeFloat(genAI.InputRate), sanitizeFloat(genAI.OutputRate), sanitizeFloat(genAI.DiscountPercent), sanitizeFloat(genAI.GlobalDiscount),
				marshalMapJSON(attrs), marshalMapJSON(labels),
				sp.UserID, sp.SessionID, sp.TenantID, sp.JobID, sp.TraceGroup,
			}, nil
		}),
	)
	if err != nil {
		return fmt.Errorf("postgres: copy spans: %w", err)
	}
	return nil
}

func scanPGSpans(rows pgx.Rows) ([]storage.Span, error) {
	var spans []storage.Span
	for rows.Next() {
		var (
			sp                   storage.Span
			genAI                storage.GenAIAttributes
			kind, status         int
			durationNs           int64
			attrsBytes, lblBytes []byte
		)
		err := rows.Scan(
			&sp.SpanID, &sp.TraceID, &sp.ParentSpanID, &sp.Name, &kind, &status, &sp.StatusMessage,
			&sp.StartTime, &sp.EndTime, &durationNs, &sp.ProjectID, &sp.Environment, &sp.ServiceName,
			&genAI.Model, &genAI.Provider, &genAI.InputTokens, &genAI.OutputTokens,
			&genAI.TotalTokens, &genAI.CostUSD, &genAI.Temperature, &genAI.MaxTokens,
			&genAI.InputContent, &genAI.OutputContent, &genAI.ReasoningContent,
			&genAI.CacheReadTokens, &genAI.CacheCreationTokens, &genAI.PromptTokens,
			&genAI.CacheCostUSD, &genAI.ThinkingTokens,
			&genAI.InputRate, &genAI.OutputRate, &genAI.DiscountPercent, &genAI.GlobalDiscount,
			&attrsBytes, &lblBytes,
			&sp.UserID, &sp.SessionID, &sp.TenantID, &sp.JobID, &sp.TraceGroup,
		)
		if err != nil {
			return nil, fmt.Errorf("postgres: scanning span: %w", err)
		}
		sp.Kind = storage.SpanKind(kind)
		sp.Status = storage.SpanStatus(status)
		sp.StartTime = sp.StartTime.UTC()
		sp.EndTime = sp.EndTime.UTC()
		sp.Duration = time.Duration(durationNs)

		if genAI.Model != "" || genAI.Provider != "" ||
			genAI.InputTokens > 0 || genAI.OutputTokens > 0 ||
			genAI.TotalTokens > 0 || genAI.CostUSD > 0 ||
			genAI.Temperature != 0 || genAI.MaxTokens != 0 ||
			genAI.CacheReadTokens > 0 || genAI.CacheCreationTokens > 0 ||
			genAI.PromptTokens > 0 || genAI.CacheCostUSD > 0 ||
			genAI.ThinkingTokens > 0 ||
			genAI.InputContent != "" || genAI.OutputContent != "" || genAI.ReasoningContent != "" {
			sp.GenAI = &genAI
		}

		if len(attrsBytes) > 0 && string(attrsBytes) != "{}" {
			_ = json.Unmarshal(attrsBytes, &sp.Attributes)
		}
		if len(lblBytes) > 0 && string(lblBytes) != "{}" {
			_ = json.Unmarshal(lblBytes, &sp.Labels)
		}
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

func (s *Store) GetTrace(ctx context.Context, traceID string) (*storage.Trace, error) {
	userID := storage.UserScopeFromContext(ctx)
	rows, err := s.pool.Query(ctx, `
		SELECT `+selectSpanColumns+`
		FROM spans
		WHERE trace_id = $1 AND ($2 = '' OR user_id = $2 OR user_id = '')
		ORDER BY start_time ASC, span_id ASC
	`, traceID, userID)
	if err != nil {
		return nil, fmt.Errorf("postgres: getting trace: %w", err)
	}
	defer rows.Close()

	spans, err := scanPGSpans(rows)
	if err != nil {
		return nil, err
	}
	if len(spans) == 0 {
		return nil, fmt.Errorf("trace %s: %w", traceID, storage.ErrNotFound)
	}
	return buildTrace(traceID, spans), nil
}

func buildPGTraceBaseFilters(b *pgArgBuilder, q storage.TraceQuery, prefix string) string {
	var clauses []string
	if q.ProjectID != "" {
		clauses = append(clauses, prefix+"project_id = "+b.add(q.ProjectID))
	}
	clauses = append(clauses, prefix+"start_time >= "+b.add(q.StartTime.UTC()))
	clauses = append(clauses, prefix+"start_time <= "+b.add(q.EndTime.UTC()))
	if q.UserID != "" {
		clauses = append(clauses, prefix+"user_id = "+b.add(q.UserID))
	}
	if q.TenantID != "" {
		clauses = append(clauses, prefix+"tenant_id = "+b.add(q.TenantID))
	}
	if q.Environment != "" {
		clauses = append(clauses, prefix+"environment = "+b.add(q.Environment))
	}
	return strings.Join(clauses, " AND ")
}

func (s *Store) QueryTraces(ctx context.Context, q storage.TraceQuery) (*storage.TraceResult, error) {
	if q.PageSize <= 0 {
		q.PageSize = 50
	}
	cursor, err := storage.DecodePageCursor(q.PageToken)
	if err != nil {
		return nil, fmt.Errorf("invalid page token: %w", err)
	}

	orderCols := map[string]string{
		"start_time":   "MIN(spans.start_time)",
		"total_tokens": "COALESCE(SUM(spans.gen_ai_total_tokens), 0)",
		"total_cost":   "COALESCE(SUM(spans.gen_ai_cost_usd), 0)",
		"duration":     "ROUND((EXTRACT(EPOCH FROM (MAX(spans.end_time) - MIN(spans.start_time))) * 1000000)::numeric)::bigint",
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

	b := &pgArgBuilder{}
	baseWhere := buildPGTraceBaseFilters(b, q, "spans.")

	var spanFilters []string
	if q.Model != "" {
		spanFilters = append(spanFilters, "gen_ai_model = "+b.add(q.Model))
	}
	if q.Provider != "" {
		spanFilters = append(spanFilters, "gen_ai_provider = "+b.add(q.Provider))
	}
	if q.Search != "" {
		spanFilters = append(spanFilters, `name LIKE '%' || `+b.add(storage.EscapeLike(q.Search))+` || '%' ESCAPE '\'`)
	}
	if q.JobID != "" {
		spanFilters = append(spanFilters, "job_id = "+b.add(q.JobID))
	}
	if q.TraceGroup != "" {
		spanFilters = append(spanFilters, "trace_group = "+b.add(q.TraceGroup))
	}

	where := baseWhere
	if len(spanFilters) > 0 {
		innerBaseWhere := buildPGTraceBaseFilters(b, q, "")
		where += " AND spans.trace_id IN (SELECT trace_id FROM spans WHERE " + innerBaseWhere + " AND " + strings.Join(spanFilters, " AND ") + ")"
	}

	var havingClauses []string
	if q.Status != 0 {
		havingClauses = append(havingClauses, "CASE WHEN MAX(CASE WHEN spans.status = 2 THEN 1 ELSE 0 END) > 0 THEN 2 ELSE 1 END = "+b.add(int(q.Status)))
	}

	// Count matching traces before applying cursor.
	countSQL := `SELECT COUNT(*) FROM (SELECT 1 FROM spans WHERE ` + where + ` GROUP BY spans.trace_id`
	if len(havingClauses) > 0 {
		countSQL += " HAVING " + strings.Join(havingClauses, " AND ")
	}
	countSQL += `) AS matching_traces`
	var totalCount int
	if err := s.pool.QueryRow(ctx, countSQL, b.args...).Scan(&totalCount); err != nil {
		return nil, fmt.Errorf("postgres: counting traces: %w", err)
	}

	if cursor.ID != "" {
		op := "<"
		if dir == "ASC" {
			op = ">"
		}
		idParam := b.add(cursor.ID)
		switch sortKey {
		case "total_cost":
			if cursor.SortFloat != nil && !math.IsNaN(*cursor.SortFloat) && !math.IsInf(*cursor.SortFloat, 0) {
				valParam := b.add(*cursor.SortFloat)
				havingClauses = append(havingClauses, fmt.Sprintf(`(%s %s %s OR (%s = %s AND spans.trace_id %s %s))`, orderExpr, op, valParam, orderExpr, valParam, op, idParam))
			} else {
				tsParam := b.add(cursor.Timestamp.UTC())
				havingClauses = append(havingClauses, fmt.Sprintf(`(MIN(spans.start_time) %s %s OR (MIN(spans.start_time) = %s AND spans.trace_id %s %s))`, op, tsParam, tsParam, op, idParam))
			}
		case "total_tokens", "span_count", "duration":
			if cursor.SortInt != nil {
				valParam := b.add(*cursor.SortInt)
				havingClauses = append(havingClauses, fmt.Sprintf(`(%s %s %s OR (%s = %s AND spans.trace_id %s %s))`, orderExpr, op, valParam, orderExpr, valParam, op, idParam))
			} else {
				tsParam := b.add(cursor.Timestamp.UTC())
				havingClauses = append(havingClauses, fmt.Sprintf(`(MIN(spans.start_time) %s %s OR (MIN(spans.start_time) = %s AND spans.trace_id %s %s))`, op, tsParam, tsParam, op, idParam))
			}
		default:
			tsParam := b.add(cursor.Timestamp.UTC())
			havingClauses = append(havingClauses, fmt.Sprintf(`(MIN(spans.start_time) %s %s OR (MIN(spans.start_time) = %s AND spans.trace_id %s %s))`, op, tsParam, tsParam, op, idParam))
		}
	}

	having := ""
	if len(havingClauses) > 0 {
		having = "HAVING " + strings.Join(havingClauses, " AND ")
	}
	limitParam := b.add(q.PageSize + 1)

	query := `
		WITH primary_models AS (
			SELECT trace_id, gen_ai_model, gen_ai_provider,
				ROW_NUMBER() OVER (PARTITION BY trace_id ORDER BY SUM(gen_ai_cost_usd) DESC) AS rn
			FROM spans
			WHERE ` + where + ` AND gen_ai_model != ''
			GROUP BY trace_id, gen_ai_model, gen_ai_provider
		)
		SELECT
			spans.trace_id,
			MIN(spans.start_time) AS start_time,
			MAX(spans.end_time) AS end_time,
			COUNT(*) AS span_count,
			SUM(CASE WHEN spans.kind = 1 THEN 1 ELSE 0 END) AS llm_count,
			COALESCE(SUM(spans.gen_ai_total_tokens), 0) AS total_tokens,
			COALESCE(SUM(spans.gen_ai_cost_usd), 0) AS total_cost,
			MAX(CASE WHEN spans.parent_span_id = '' THEN spans.name ELSE '' END) AS root_name,
			COALESCE(MAX(pm.gen_ai_model), '') AS primary_model,
			COALESCE(MAX(pm.gen_ai_provider), '') AS primary_provider,
			CASE WHEN MAX(CASE WHEN spans.status = 2 THEN 1 ELSE 0 END) > 0 THEN 2 WHEN MAX(CASE WHEN spans.status = 1 THEN 1 ELSE 0 END) > 0 THEN 1 ELSE 0 END AS status,
			MAX(spans.user_id) AS user_id,
			MAX(spans.tenant_id) AS tenant_id,
			MAX(spans.job_id) AS job_id
		FROM spans
		LEFT JOIN primary_models pm ON pm.trace_id = spans.trace_id AND pm.rn = 1
		WHERE ` + where + `
		GROUP BY spans.trace_id
		` + having + `
		ORDER BY ` + orderExpr + ` ` + dir + `, spans.trace_id ` + dir + `
		LIMIT ` + limitParam

	rows, err := s.pool.Query(ctx, query, b.args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: querying traces: %w", err)
	}
	defer rows.Close()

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
			return nil, fmt.Errorf("postgres: scanning trace summary: %w", err)
		}
		t.StartTime = start.UTC()
		t.Duration = end.Sub(start)
		t.Status = storage.SpanStatus(status)
		t.ProjectID = q.ProjectID
		traces = append(traces, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: iterating traces: %w", err)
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

func (s *Store) SearchSpans(ctx context.Context, q storage.SpanQuery) (*storage.SpanResult, error) {
	if q.PageSize <= 0 {
		q.PageSize = 50
	}
	cursor, err := storage.DecodePageCursor(q.PageToken)
	if err != nil {
		return nil, fmt.Errorf("invalid page token: %w", err)
	}

	b := &pgArgBuilder{}
	clauses := []string{
		"start_time >= " + b.add(q.StartTime.UTC()),
		"start_time <= " + b.add(q.EndTime.UTC()),
	}
	if q.ProjectID != "" {
		clauses = append(clauses, "project_id = "+b.add(q.ProjectID))
	}
	if q.Kind != 0 {
		clauses = append(clauses, "kind = "+b.add(int(q.Kind)))
	}
	if q.Model != "" {
		clauses = append(clauses, "gen_ai_model = "+b.add(q.Model))
	}
	if q.NameContains != "" {
		clauses = append(clauses, `name LIKE '%' || `+b.add(storage.EscapeLike(q.NameContains))+` || '%' ESCAPE '\'`)
	}
	if q.UserID != "" {
		clauses = append(clauses, "user_id = "+b.add(q.UserID))
	}
	if q.TenantID != "" {
		clauses = append(clauses, "tenant_id = "+b.add(q.TenantID))
	}
	if q.JobID != "" {
		clauses = append(clauses, "job_id = "+b.add(q.JobID))
	}
	if q.TraceGroup != "" {
		clauses = append(clauses, "trace_group = "+b.add(q.TraceGroup))
	}
	where := strings.Join(clauses, " AND ")

	var totalCount int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM spans WHERE `+where, b.args...).Scan(&totalCount); err != nil {
		return nil, fmt.Errorf("postgres: counting spans: %w", err)
	}

	if cursor.ID != "" {
		tsP := b.add(cursor.Timestamp.UTC())
		idP := b.add(cursor.ID)
		where += fmt.Sprintf(` AND (start_time < %s OR (start_time = %s AND span_id < %s))`, tsP, tsP, idP)
	}
	limitP := b.add(q.PageSize + 1)

	rows, err := s.pool.Query(ctx, `
		SELECT `+selectSpanColumns+`
		FROM spans
		WHERE `+where+`
		ORDER BY start_time DESC, span_id DESC
		LIMIT `+limitP, b.args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: searching spans: %w", err)
	}
	defer rows.Close()

	spans, err := scanPGSpans(rows)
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

func buildPGUsageFilters(b *pgArgBuilder, q storage.UsageQuery) string {
	clauses := []string{
		"start_time >= " + b.add(q.StartTime.UTC()),
		"start_time <= " + b.add(q.EndTime.UTC()),
	}
	if q.ProjectID != "" {
		clauses = append(clauses, "project_id = "+b.add(q.ProjectID))
	}
	if q.Environment != "" {
		clauses = append(clauses, "environment = "+b.add(q.Environment))
	}
	if q.UserID != "" {
		clauses = append(clauses, "user_id = "+b.add(q.UserID))
	}
	if q.TenantID != "" {
		clauses = append(clauses, "tenant_id = "+b.add(q.TenantID))
	}
	return strings.Join(clauses, " AND ")
}

func (s *Store) GetUsageSummary(ctx context.Context, q storage.UsageQuery) (*storage.UsageSummary, error) {
	b := &pgArgBuilder{}
	llmKind := b.add(int(storage.SpanKindLLM))
	where := buildPGUsageFilters(b, q)

	var summary storage.UsageSummary
	err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(DISTINCT trace_id),
			COUNT(*),
			COALESCE(SUM(CASE WHEN kind = `+llmKind+` THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(gen_ai_input_tokens), 0),
			COALESCE(SUM(gen_ai_output_tokens), 0),
			COALESCE(SUM(gen_ai_cost_usd), 0),
			COALESCE(
				AVG(CASE WHEN parent_span_id = '' THEN duration_ns ELSE NULL END),
				AVG(CASE WHEN kind = `+llmKind+` THEN duration_ns ELSE NULL END),
				0
			)::double precision / 1000000.0,
			CASE WHEN COUNT(DISTINCT trace_id) > 0
				THEN COUNT(DISTINCT CASE WHEN status = 2 THEN trace_id ELSE NULL END)::double precision / COUNT(DISTINCT trace_id)
				ELSE 0 END,
			COALESCE(SUM(gen_ai_cache_read_tokens), 0),
			COALESCE(SUM(gen_ai_cache_creation_tokens), 0),
			COALESCE(SUM(gen_ai_prompt_tokens), 0),
			COALESCE(SUM(gen_ai_cache_cost_usd), 0),
			COALESCE(SUM(gen_ai_thinking_tokens), 0)
		FROM spans
		WHERE `+where, b.args...).Scan(
		&summary.TotalTraces, &summary.TotalSpans, &summary.TotalLLMCalls,
		&summary.TotalInputTokens, &summary.TotalOutputTokens, &summary.TotalCostUSD,
		&summary.AvgLatencyMs, &summary.ErrorRate,
		&summary.TotalCacheReadTokens, &summary.TotalCacheCreationTokens,
		&summary.TotalPromptTokens, &summary.TotalCacheCostUSD,
		&summary.TotalThinkingTokens,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: querying usage summary: %w", err)
	}
	return &summary, nil
}

func (s *Store) GetModelBreakdown(ctx context.Context, q storage.UsageQuery) ([]storage.ModelUsage, error) {
	b := &pgArgBuilder{}
	where := buildPGUsageFilters(b, q)

	rows, err := s.pool.Query(ctx, `
		SELECT
			gen_ai_model,
			gen_ai_provider,
			COUNT(*),
			COALESCE(SUM(gen_ai_input_tokens), 0),
			COALESCE(SUM(gen_ai_output_tokens), 0),
			COALESCE(SUM(gen_ai_cost_usd), 0),
			COALESCE(AVG(duration_ns), 0)::double precision / 1000000.0,
			COALESCE(SUM(gen_ai_cache_read_tokens), 0),
			COALESCE(SUM(gen_ai_cache_creation_tokens), 0),
			COALESCE(SUM(gen_ai_prompt_tokens), 0),
			COALESCE(SUM(gen_ai_cache_cost_usd), 0),
			COALESCE(SUM(gen_ai_thinking_tokens), 0)
		FROM spans
		WHERE `+where+` AND gen_ai_model != ''
		GROUP BY gen_ai_model, gen_ai_provider
		ORDER BY SUM(gen_ai_cost_usd) DESC
	`, b.args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: querying model breakdown: %w", err)
	}
	defer rows.Close()

	var models []storage.ModelUsage
	for rows.Next() {
		var m storage.ModelUsage
		if err := rows.Scan(
			&m.Model, &m.Provider, &m.CallCount,
			&m.InputTokens, &m.OutputTokens, &m.CostUSD, &m.AvgLatencyMs,
			&m.CacheReadTokens, &m.CacheCreationTokens,
			&m.PromptTokens, &m.CacheCostUSD, &m.ThinkingTokens,
		); err != nil {
			return nil, fmt.Errorf("postgres: scanning model breakdown: %w", err)
		}
		models = append(models, m)
	}
	return models, rows.Err()
}

func (s *Store) queryLeaderboard(ctx context.Context, q storage.UsageQuery, limit int, groupCol string) ([]leaderboardRow, error) {
	if limit <= 0 {
		limit = 20
	}
	b := &pgArgBuilder{}
	llmKind := b.add(int(storage.SpanKindLLM))
	where := buildPGUsageFilters(b, q)
	limitP := b.add(limit)

	query := fmt.Sprintf(`
		WITH top_models AS (
			SELECT %s AS grp_id, gen_ai_model,
				ROW_NUMBER() OVER (PARTITION BY %s ORDER BY SUM(gen_ai_cost_usd) DESC) AS rn
			FROM spans
			WHERE %s AND %s != '' AND gen_ai_model != ''
			GROUP BY %s, gen_ai_model
		)
		SELECT
			spans.%s,
			COUNT(DISTINCT spans.trace_id),
			COALESCE(SUM(spans.gen_ai_total_tokens), 0),
			COALESCE(SUM(spans.gen_ai_cost_usd), 0),
			COALESCE(
				AVG(CASE WHEN spans.parent_span_id = '' THEN spans.duration_ns ELSE NULL END),
				AVG(CASE WHEN spans.kind = %s THEN spans.duration_ns ELSE NULL END),
				0
			)::double precision / 1000000.0,
			COALESCE(MAX(tm.gen_ai_model), '')
		FROM spans
		LEFT JOIN top_models tm ON tm.grp_id = spans.%s AND tm.rn = 1
		WHERE %s AND spans.%s != ''
		GROUP BY spans.%s
		ORDER BY SUM(spans.gen_ai_cost_usd) DESC, spans.%s ASC
		LIMIT %s
	`, groupCol, groupCol, where, groupCol, groupCol, groupCol, llmKind, groupCol, where, groupCol, groupCol, groupCol, limitP)

	rows, err := s.pool.Query(ctx, query, b.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []leaderboardRow
	for rows.Next() {
		var r leaderboardRow
		if err := rows.Scan(&r.id, &r.callCount, &r.totalTokens, &r.costUSD, &r.avgLatencyMs, &r.topModel); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type leaderboardRow struct {
	id           string
	callCount    int64
	totalTokens  int64
	costUSD      float64
	avgLatencyMs float64
	topModel     string
}

func (s *Store) GetUserLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.UserUsageSummary, error) {
	rows, err := s.queryLeaderboard(ctx, q, limit, "user_id")
	if err != nil {
		return nil, fmt.Errorf("postgres: querying user leaderboard: %w", err)
	}
	out := make([]storage.UserUsageSummary, len(rows))
	for i, r := range rows {
		out[i] = storage.UserUsageSummary{
			UserID:       r.id,
			CallCount:    r.callCount,
			TotalTokens:  r.totalTokens,
			CostUSD:      r.costUSD,
			AvgLatencyMs: r.avgLatencyMs,
			TopModel:     r.topModel,
		}
	}
	return out, nil
}

func (s *Store) GetTenantLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.TenantUsageSummary, error) {
	rows, err := s.queryLeaderboard(ctx, q, limit, "tenant_id")
	if err != nil {
		return nil, fmt.Errorf("postgres: querying tenant leaderboard: %w", err)
	}
	out := make([]storage.TenantUsageSummary, len(rows))
	for i, r := range rows {
		out[i] = storage.TenantUsageSummary{
			TenantID:     r.id,
			CallCount:    r.callCount,
			TotalTokens:  r.totalTokens,
			CostUSD:      r.costUSD,
			AvgLatencyMs: r.avgLatencyMs,
			TopModel:     r.topModel,
		}
	}
	return out, nil
}

func (s *Store) GetJobLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.JobUsageSummary, error) {
	rows, err := s.queryLeaderboard(ctx, q, limit, "job_id")
	if err != nil {
		return nil, fmt.Errorf("postgres: querying job leaderboard: %w", err)
	}
	out := make([]storage.JobUsageSummary, len(rows))
	for i, r := range rows {
		out[i] = storage.JobUsageSummary{
			JobID:        r.id,
			CallCount:    r.callCount,
			TotalTokens:  r.totalTokens,
			CostUSD:      r.costUSD,
			AvgLatencyMs: r.avgLatencyMs,
			TopModel:     r.topModel,
		}
	}
	return out, nil
}

// ──────────────────────────────────────────
// Doris Backfill Sync Cursor
// ──────────────────────────────────────────

// SyncCursor tracks the latest span synced from CNPG hot storage to Doris.
type SyncCursor struct {
	LastSyncedStartTime time.Time
	LastSyncedSpanID    string
}

// GetDorisSyncCursor fetches the named sync cursor (returns zero SyncCursor if not yet initialized).
func (s *Store) GetDorisSyncCursor(ctx context.Context, cursorID string) (*SyncCursor, error) {
	if cursorID == "" {
		cursorID = "default"
	}
	var c SyncCursor
	err := s.pool.QueryRow(ctx, `
		SELECT last_synced_start_time, last_synced_span_id
		FROM doris_sync_cursor WHERE id = $1
	`, cursorID).Scan(&c.LastSyncedStartTime, &c.LastSyncedSpanID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return &SyncCursor{}, nil
		}
		return nil, fmt.Errorf("postgres: getting doris sync cursor: %w", err)
	}
	c.LastSyncedStartTime = c.LastSyncedStartTime.UTC()
	return &c, nil
}

// UpdateDorisSyncCursor upserts the named sync cursor.
func (s *Store) UpdateDorisSyncCursor(ctx context.Context, cursorID string, cursor SyncCursor) error {
	if cursorID == "" {
		cursorID = "default"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO doris_sync_cursor (id, last_synced_start_time, last_synced_span_id, updated_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO UPDATE SET
			last_synced_start_time = EXCLUDED.last_synced_start_time,
			last_synced_span_id = EXCLUDED.last_synced_span_id,
			updated_at = EXCLUDED.updated_at
	`, cursorID, cursor.LastSyncedStartTime.UTC(), cursor.LastSyncedSpanID, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("postgres: updating doris sync cursor: %w", err)
	}
	return nil
}

// ReadSpansAfterCursor reads up to limit spans strictly after the given (start_time, span_id) cursor.
func (s *Store) ReadSpansAfterCursor(ctx context.Context, cursor SyncCursor, limit int) ([]storage.Span, error) {
	if limit <= 0 {
		limit = 5000
	}
	var (
		rows pgx.Rows
		err  error
	)
	if cursor.LastSyncedStartTime.IsZero() {
		rows, err = s.pool.Query(ctx, `
			SELECT `+selectSpanColumns+`
			FROM spans
			ORDER BY start_time ASC, span_id ASC
			LIMIT $1
		`, limit)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT `+selectSpanColumns+`
			FROM spans
			WHERE (start_time > $1 OR (start_time = $1 AND span_id > $2))
			ORDER BY start_time ASC, span_id ASC
			LIMIT $3
		`, cursor.LastSyncedStartTime.UTC(), cursor.LastSyncedSpanID, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: reading spans after cursor: %w", err)
	}
	defer rows.Close()
	return scanPGSpans(rows)
}
