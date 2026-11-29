package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/candelahq/candela/pkg/attribution"
	"github.com/candelahq/candela/pkg/processor"
	"github.com/candelahq/candela/pkg/proxy"
	"github.com/candelahq/candela/pkg/session"
	"github.com/candelahq/candela/pkg/storage"
)

type ctxKeyBodyExpansion struct{}

const maxInternalBodyExpansion int64 = 4096

// spanCapture wraps an HTTP handler (typically the local proxy) and captures
// request/response data to emit observability spans via the span processor.
// Handles both streaming (SSE) and non-streaming OpenAI-format responses.
type spanCapture struct {
	next                http.Handler
	proc                *processor.SpanProcessor
	resolver            session.SessionResolver
	maxRequestBodyBytes int64
}

// newSpanCapture creates a span-capturing middleware.
func newSpanCapture(next http.Handler, proc *processor.SpanProcessor, resolver session.SessionResolver) http.Handler {
	return newSpanCaptureWithLimit(next, proc, resolver, 0)
}

// newSpanCaptureWithLimit creates a span-capturing middleware with an explicit
// incoming request body cap in bytes (values <= 0 fall back to proxy.DefaultMaxRequestBodyBytes).
func newSpanCaptureWithLimit(next http.Handler, proc *processor.SpanProcessor, resolver session.SessionResolver, maxBodyBytes int64) http.Handler {
	if proc == nil {
		return next // no processor → passthrough
	}
	return &spanCapture{
		next:                next,
		proc:                proc,
		resolver:            resolver,
		maxRequestBodyBytes: maxBodyBytes,
	}
}

func (s *spanCapture) effectiveMaxRequestBodyBytes() int64 {
	if s.maxRequestBodyBytes > 0 {
		return s.maxRequestBodyBytes
	}
	return proxy.DefaultMaxRequestBodyBytes
}

func (s *spanCapture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Only capture chat completions.
	if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
		s.next.ServeHTTP(w, r)
		return
	}

	start := time.Now()

	limit := s.effectiveMaxRequestBodyBytes()
	if extra, ok := r.Context().Value(ctxKeyBodyExpansion{}).(int64); ok && extra > 0 {
		limit += min(extra, maxInternalBodyExpansion)
	}

	// Read and replay request body (bounded by effective limit + bounded internal expansion).
	reqBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			proxy.ProxyErrorResponse(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error")
		} else {
			proxy.ProxyErrorResponse(w, http.StatusBadRequest, "failed to read request body", "invalid_request_error")
		}
		return
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(reqBody))
	r.ContentLength = int64(len(reqBody))

	// Parse request for model name, input content, and raw messages.
	var chatReq struct {
		Model    string          `json:"model"`
		Stream   *bool           `json:"stream"`
		Messages json.RawMessage `json:"messages"`
	}
	_ = json.Unmarshal(reqBody, &chatReq)

	// Decode messages for input content extraction.
	var msgs []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	_ = json.Unmarshal(chatReq.Messages, &msgs)

	// Extract input content now to avoid re-parsing later.
	var inputContent string
	if len(msgs) > 0 {
		last := msgs[len(msgs)-1]
		runes := []rune(last.Content)
		if len(runes) > 500 {
			inputContent = string(runes[:500]) + "..."
		} else {
			inputContent = last.Content
		}
	}

	// Resolve session ID.
	var sessionID string
	if s.resolver != nil {
		sessionID = s.resolver.Resolve(session.SessionInfo{
			Model:    chatReq.Model,
			Messages: chatReq.Messages, // pass raw JSON directly, no re-marshal
			Headers:  r.Header,
		})
		// Inject header so downstream (lm_handler → remote proxy) can see it.
		if sessionID != "" {
			r.Header.Set("X-Session-Id", sessionID)
		}
	}

	// Extract tenant and job IDs for attribution.
	attr := attribution.FromRequest(r)
	tenantID, jobID := attr.TenantID, attr.JobID

	// Capture response.
	rec := &responseCapture{ResponseWriter: w}
	s.next.ServeHTTP(rec, r)

	duration := time.Since(start)

	// Build the span asynchronously to not block the response.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("recovered panic in async goroutine",
					"panic", r,
					"stack", string(debug.Stack()),
				)
			}
		}()
		s.buildSpan(chatReq.Model, chatReq.Stream, inputContent, rec.body.Bytes(), rec.statusCode, start, duration, sessionID, tenantID, jobID)
	}()
}

func (s *spanCapture) buildSpan(model string, stream *bool, inputContent string, respBody []byte, statusCode int, start time.Time, duration time.Duration, sessionID, tenantID, jobID string) {
	var inputTokens, outputTokens, totalTokens int64

	isStreaming := stream != nil && *stream

	if isStreaming {
		// Parse SSE stream — usage is in the final data chunk.
		inputTokens, outputTokens, totalTokens = parseSSEUsage(respBody)
	} else {
		// Parse JSON response for usage.
		var resp struct {
			Usage struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
				TotalTokens      int64 `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(respBody, &resp); err == nil {
			inputTokens = resp.Usage.PromptTokens
			outputTokens = resp.Usage.CompletionTokens
			totalTokens = resp.Usage.TotalTokens
		}
	}

	if totalTokens == 0 {
		totalTokens = inputTokens + outputTokens
	}

	spanStatus := storage.SpanStatusOK
	if statusCode >= 400 {
		spanStatus = storage.SpanStatusError
	}

	span := storage.Span{
		SpanID:    proxy.GenerateSpanID(),
		TraceID:   proxy.GenerateTraceID(),
		Name:      "chat " + model,
		Kind:      storage.SpanKindLLM,
		Status:    spanStatus,
		StartTime: start,
		EndTime:   start.Add(duration),
		Duration:  duration,
		ProjectID: "local",
		SessionID: sessionID,
		TenantID:  tenantID,
		JobID:     jobID,
		GenAI: &storage.GenAIAttributes{
			Model:        model,
			Provider:     "local",
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
			TotalTokens:  totalTokens,
			InputContent: inputContent,
		},
	}

	s.proc.Submit(span)
	slog.Debug("span captured", "model", model, "tokens", totalTokens, "duration", duration.Round(time.Millisecond))
}

// parseSSEUsage extracts token usage from the final SSE data chunk.
// Ollama and OpenAI-compatible servers include usage in the last chunk.
// Iterates backwards using bytes.LastIndex to avoid allocating slices
// for the entire response body.
func parseSSEUsage(body []byte) (input, output, total int64) {
	prefix := []byte("data: ")
	done := []byte("[DONE]")

	// Walk backwards through newline-delimited lines.
	for end := len(body); end > 0; {
		nl := bytes.LastIndexByte(body[:end], '\n')
		var line []byte
		if nl >= 0 {
			line = body[nl+1 : end]
			end = nl
		} else {
			line = body[:end]
			end = 0
		}
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, prefix) {
			continue
		}
		data := bytes.TrimPrefix(line, prefix)
		if bytes.Equal(data, done) {
			continue
		}
		var chunk struct {
			Usage struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
				TotalTokens      int64 `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(data, &chunk); err == nil && chunk.Usage.TotalTokens > 0 {
			return chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens, chunk.Usage.TotalTokens
		}
	}
	return 0, 0, 0
}

// responseCapture wraps ResponseWriter to buffer the response body.
// Buffer is capped at 1MB to prevent OOM on large streaming responses.
type responseCapture struct {
	http.ResponseWriter
	body       bytes.Buffer
	statusCode int
	capped     bool // true if we stopped buffering due to size
}

const maxCaptureBytes = 1 << 20 // 1MB

func (r *responseCapture) WriteHeader(code int) {
	r.statusCode = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseCapture) Write(b []byte) (int, error) {
	if r.statusCode == 0 {
		r.statusCode = http.StatusOK // match net/http implicit behavior
	}
	if !r.capped {
		if r.body.Len()+len(b) > maxCaptureBytes {
			// Write what fits, then stop buffering.
			remaining := maxCaptureBytes - r.body.Len()
			if remaining > 0 {
				r.body.Write(b[:remaining])
			}
			r.capped = true
		} else {
			r.body.Write(b)
		}
	}
	return r.ResponseWriter.Write(b)
}

func (r *responseCapture) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
