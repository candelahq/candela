package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

// tracesHandler serves the /_local/api/traces REST endpoint for querying
// locally-captured spans in solo mode.
type tracesHandler struct {
	reader storage.SpanReader
}

// recentSpanResponse is the JSON response for the traces endpoint.
type recentSpanResponse struct {
	Spans []spanJSON `json:"spans"`
	Count int        `json:"count"`
}

type spanJSON struct {
	SpanID              string  `json:"span_id"`
	TraceID             string  `json:"trace_id"`
	Model               string  `json:"model"`
	Provider            string  `json:"provider"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	TotalTokens         int64   `json:"total_tokens"`
	CostUSD             float64 `json:"cost_usd"`
	DurationMs          float64 `json:"duration_ms"`
	Status              string  `json:"status"`
	Timestamp           string  `json:"timestamp"`
	Name                string  `json:"name"`
	TenantID            string  `json:"tenant_id,omitempty"`
	JobID               string  `json:"job_id,omitempty"`
	CacheReadTokens     int64   `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int64   `json:"cache_creation_tokens,omitempty"`
	PromptTokens        int64   `json:"prompt_tokens,omitempty"`
	CacheCostUSD        float64 `json:"cache_cost_usd,omitempty"`
	ThinkingTokens      int64   `json:"thinking_tokens,omitempty"`
}

func newTracesHandler(reader storage.SpanReader) http.Handler {
	if reader == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "traces not available — no storage configured"})
		})
	}
	return &tracesHandler{reader: reader}
}

func (h *tracesHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse limit from query param (default 50, max 200).
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 200 {
		limit = 200
	}

	// Query recent spans (LLM kind = 1).
	now := time.Now()
	weekAgo := now.Add(-7 * 24 * time.Hour)

	result, err := h.reader.SearchSpans(r.Context(), storage.SpanQuery{
		ProjectID: "local",
		StartTime: weekAgo,
		EndTime:   now,
		Kind:      storage.SpanKindLLM,
		PageSize:  limit,
		TenantID:  r.URL.Query().Get("tenant_id"),
		JobID:     r.URL.Query().Get("job_id"),
	})
	if err != nil {
		slog.Error("failed to query traces", "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to query traces"})
		return
	}

	// Convert to JSON response.
	spans := make([]spanJSON, 0, len(result.Spans))
	for _, s := range result.Spans {
		sj := spanJSON{
			SpanID:     s.SpanID,
			TraceID:    s.TraceID,
			Name:       s.Name,
			DurationMs: float64(s.Duration.Milliseconds()),
			Status:     statusString(s.Status),
			Timestamp:  s.StartTime.Format(time.RFC3339),
			TenantID:   s.TenantID,
			JobID:      s.JobID,
		}
		if s.GenAI != nil {
			sj.Model = s.GenAI.Model
			sj.Provider = s.GenAI.Provider
			sj.InputTokens = s.GenAI.InputTokens
			sj.OutputTokens = s.GenAI.OutputTokens
			sj.TotalTokens = s.GenAI.TotalTokens
			sj.CostUSD = s.GenAI.CostUSD
			sj.CacheReadTokens = s.GenAI.CacheReadTokens
			sj.CacheCreationTokens = s.GenAI.CacheCreationTokens
			sj.PromptTokens = s.GenAI.PromptTokens
			sj.CacheCostUSD = s.GenAI.CacheCostUSD
			sj.ThinkingTokens = s.GenAI.ThinkingTokens
		}
		spans = append(spans, sj)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(recentSpanResponse{
		Spans: spans,
		Count: len(spans),
	})
}

func statusString(s storage.SpanStatus) string {
	switch s {
	case storage.SpanStatusOK:
		return "ok"
	case storage.SpanStatusError:
		return "error"
	default:
		return "unset"
	}
}
