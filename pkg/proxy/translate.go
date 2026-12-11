package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// VertexAIUpstreamURL returns the correct upstream URL for a Vertex AI region.
// The global endpoint uses "https://aiplatform.googleapis.com" (no region prefix),
// multi-region endpoints ("us", "eu") use "https://aiplatform.{region}.rep.googleapis.com",
// and single-region endpoints use "https://{region}-aiplatform.googleapis.com".
func VertexAIUpstreamURL(region string) string {
	switch region {
	case "global":
		return "https://aiplatform.googleapis.com"
	case "us":
		return "https://aiplatform.us.rep.googleapis.com"
	case "eu":
		return "https://aiplatform.eu.rep.googleapis.com"
	default:
		return fmt.Sprintf("https://%s-aiplatform.googleapis.com", region)
	}
}

// dateVersionRe matches a trailing date suffix like "-20250514" at the end of a model name.
var dateVersionRe = regexp.MustCompile(`-(\d{8})$`)

// ModelNameInfo holds parsed model name variants for different contexts.
type ModelNameInfo struct {
	// Raw is the model name as received from the client (e.g. "claude-sonnet-4-20250514").
	Raw string
	// VertexAI is the model name formatted for Vertex AI (e.g. "claude-sonnet-4-20250514@20250514").
	VertexAI string
	// Display is the clean model name without the date suffix (e.g. "claude-sonnet-4").
	Display string
}

// ParseModelName extracts date version info from an Anthropic model name.
// Input: "claude-sonnet-4-20250514" → VertexAI: "claude-sonnet-4-20250514@20250514", Display: "claude-sonnet-4"
// Input: "claude-3-5-sonnet-20241022" → VertexAI: "claude-3-5-sonnet@20241022", Display: "claude-3-5-sonnet"
func ParseModelName(raw string) ModelNameInfo {
	info := ModelNameInfo{Raw: raw}

	matches := dateVersionRe.FindStringSubmatch(raw)
	if len(matches) == 2 {
		date := matches[1]
		baseName := raw[:len(raw)-len(date)-1] // strip "-YYYYMMDD"
		info.VertexAI = baseName + "@" + date
		info.Display = baseName
	} else {
		// No date suffix — pass through as-is.
		info.VertexAI = raw
		info.Display = raw
	}

	return info
}

// ====================================================================
// AnthropicFormatTranslator — implements FormatTranslator
// ====================================================================

// CachingMode controls how cache_control breakpoints are injected into
// Anthropic requests. This determines the caching strategy for Vertex AI.
type CachingMode string

const (
	// CachingOff disables cache_control injection entirely.
	CachingOff CachingMode = "off"
	// CachingAuto injects cache_control on both the system prompt and the
	// last user message — Anthropic's recommended two-breakpoint pattern.
	// This is the default for maximum cost savings.
	CachingAuto CachingMode = "auto"
	// CachingSystemOnly injects cache_control on the system prompt only.
	// Useful when conversation history changes frequently.
	CachingSystemOnly CachingMode = "system-only"
)

// CacheTTL controls the time-to-live for Anthropic prompt cache entries.
// Orthogonal to CachingMode: mode controls *where* breakpoints go,
// TTL controls *how long* cache entries live.
type CacheTTL string

const (
	// CacheTTL5m is the default 5-minute cache duration.
	// Cache writes cost 1.25x base input price.
	CacheTTL5m CacheTTL = "5m"
	// CacheTTL1h is the extended 1-hour cache duration.
	// Cache writes cost 2x base input price, but cache reads
	// remain at 0.1x — ideal for long coding sessions.
	CacheTTL1h CacheTTL = "1h"
)

// CacheTTLHeader is the HTTP header name for per-request cache TTL overrides.
// Clients can send X-Candela-Cache-TTL: 5m|1h to override
// the server's default TTL on a per-request basis.
const CacheTTLHeader = "X-Candela-Cache-TTL"

// CachingHeader is the HTTP header name for per-request caching overrides.
// Clients can send X-Candela-Caching: off|auto|system-only to override
// the server's default caching mode on a per-request basis.
const CachingHeader = "X-Candela-Caching"

// ParseCachingMode converts a config string to a CachingMode.
// Supports backward compatibility: "true"/"1" → auto, "false"/"0"/"" → off.
func ParseCachingMode(s string) CachingMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "auto", "true", "1":
		return CachingAuto
	case "system-only", "system_only", "system":
		return CachingSystemOnly
	case "off", "false", "0", "":
		return CachingOff
	default:
		slog.Warn("unrecognized caching mode, defaulting to off",
			"input", s,
			"valid_modes", "off, auto, system-only")
		return CachingOff
	}
}

// ParseCacheTTL converts a config string to a CacheTTL.
// Accepts: "5m", "5min", "" (default) → 5m; "1h", "1hr", "1hour", "60m" → 1h.
func ParseCacheTTL(s string) CacheTTL {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1h", "1hr", "1hour", "60m":
		return CacheTTL1h
	case "5m", "5min", "", "default":
		return CacheTTL5m
	default:
		slog.Warn("unrecognized cache TTL, defaulting to 5m",
			"input", s,
			"valid_ttls", "5m, 1h")
		return CacheTTL5m
	}
}

// buildCacheControl returns the cache_control map for injection into
// Anthropic request bodies. When ttl is CacheTTL1h, includes "ttl": "1h".
// When ttl is CacheTTL5m (default), omits the ttl field for backward compat.
func buildCacheControl(ttl CacheTTL) map[string]string {
	cc := map[string]string{"type": "ephemeral"}
	if ttl == CacheTTL1h {
		cc["ttl"] = "1h"
	}
	return cc
}

// AnthropicFormatTranslator translates between OpenAI Chat Completions format
// and Anthropic Messages format.
type AnthropicFormatTranslator struct {
	cachingMode atomic.Value // stores CachingMode; default is CachingAuto
	cacheTTL    atomic.Value // stores CacheTTL; default is CacheTTL5m
}

// SetCachingMode sets the caching strategy. Safe to call concurrently.
func (t *AnthropicFormatTranslator) SetCachingMode(mode CachingMode) {
	t.cachingMode.Store(mode)
}

// GetCachingMode returns the current caching strategy.
func (t *AnthropicFormatTranslator) GetCachingMode() CachingMode {
	v := t.cachingMode.Load()
	if v == nil {
		return CachingAuto // default: caching enabled
	}
	return v.(CachingMode)
}

// SetCacheTTL sets the cache TTL duration. Safe to call concurrently.
func (t *AnthropicFormatTranslator) SetCacheTTL(ttl CacheTTL) {
	t.cacheTTL.Store(ttl)
}

// GetCacheTTL returns the current cache TTL duration.
func (t *AnthropicFormatTranslator) GetCacheTTL() CacheTTL {
	v := t.cacheTTL.Load()
	if v == nil {
		return CacheTTL5m // default: 5-minute TTL
	}
	return v.(CacheTTL)
}

// --- Request Translation: OpenAI → Anthropic ---

// TranslateRequest converts an OpenAI request using the translator's configured
// caching mode and TTL. Both are snapshotted once at the start of the call,
// ensuring a consistent view even if another goroutine changes them concurrently.
func (t *AnthropicFormatTranslator) TranslateRequest(body []byte) ([]byte, string, error) {
	return t.translateRequestFull(body, t.GetCachingMode(), t.GetCacheTTL())
}

// TranslateRequestWithMode converts an OpenAI request using an explicit caching
// mode. This is used for per-request header overrides (X-Candela-Caching) to
// avoid mutating shared translator state, which would race with concurrent requests.
func (t *AnthropicFormatTranslator) TranslateRequestWithMode(body []byte, mode CachingMode) ([]byte, string, error) {
	return t.translateRequestFull(body, mode, t.GetCacheTTL())
}

// TranslateRequestWithModeAndTTL converts an OpenAI request using explicit
// caching mode and TTL. Used for per-request header overrides.
func (t *AnthropicFormatTranslator) TranslateRequestWithModeAndTTL(body []byte, mode CachingMode, ttl CacheTTL) ([]byte, string, error) {
	return t.translateRequestFull(body, mode, ttl)
}

func (t *AnthropicFormatTranslator) translateRequestFull(body []byte, mode CachingMode, ttl CacheTTL) ([]byte, string, error) {
	var oaiReq openAIRequest
	if err := json.Unmarshal(body, &oaiReq); err != nil {
		return nil, "", fmt.Errorf("invalid OpenAI request: %w", err)
	}

	anthReq := anthropicRequest{
		// Note: Model is NOT included in the body for Vertex AI.
		// Vertex AI identifies the model from the URL path.
		MaxTokens:        oaiReq.MaxTokens,
		Stream:           oaiReq.Stream,
		AnthropicVersion: "vertex-2023-10-16",
	}

	// Default max_tokens if unset (required for Anthropic).
	if anthReq.MaxTokens == 0 {
		anthReq.MaxTokens = 4096
	}

	if oaiReq.Temperature != nil {
		anthReq.Temperature = oaiReq.Temperature
	}
	if oaiReq.TopP != nil {
		anthReq.TopP = oaiReq.TopP
	}

	// Translate tools if present (OpenAI → Anthropic format).
	if len(oaiReq.Tools) > 0 {
		for _, tool := range oaiReq.Tools {
			if tool.Type == "function" && tool.Function != nil {
				anthTool := anthropicTool{
					Name:        tool.Function.Name,
					Description: tool.Function.Description,
					InputSchema: tool.Function.Parameters,
				}
				anthReq.Tools = append(anthReq.Tools, anthTool)
			}
		}
	}

	// Translate OpenAI structured outputs (response_format: {type: "json_schema", json_schema: {schema: ...}})
	// to Anthropic's native output_config.format.
	if oaiReq.ResponseFormat != nil && oaiReq.ResponseFormat.Type == "json_schema" {
		if oaiReq.ResponseFormat.JSONSchema == nil || oaiReq.ResponseFormat.JSONSchema.Schema == nil {
			return nil, "", fmt.Errorf("unsupported response_format json_schema for Anthropic: schema is required")
		}
		schema, err := normalizeAnthropicJSONSchema(oaiReq.ResponseFormat.JSONSchema.Schema)
		if err != nil {
			return nil, "", err
		}
		anthReq.OutputConfig = &anthropicOutputConfig{
			Format: &anthropicOutputFormat{
				Type:   "json_schema",
				Schema: schema,
			},
		}
	}

	// Translate messages: system, user, assistant (with tool_calls), tool results.
	for _, msg := range oaiReq.Messages {
		switch msg.Role {
		case "system":
			// OpenAI allows system content as a string or an array of content blocks.
			switch c := msg.Content.(type) {
			case string:
				if c == "" {
					break
				}
				if mode == CachingAuto || mode == CachingSystemOnly {
					anthReq.System = []interface{}{
						map[string]interface{}{
							"type":          "text",
							"text":          c,
							"cache_control": buildCacheControl(ttl),
						},
					}
				} else {
					anthReq.System = c
				}
			case []interface{}:
				// Array of content blocks — pass through as-is.
				if (mode == CachingAuto || mode == CachingSystemOnly) && len(c) > 0 {
					// Add cache_control to the last block.
					if block, ok := c[len(c)-1].(map[string]interface{}); ok {
						block["cache_control"] = buildCacheControl(ttl)
					}
				}
				anthReq.System = c
			}

		case "assistant":
			if len(msg.ToolCalls) > 0 {
				// Assistant message with tool_calls → content blocks with tool_use.
				var contentBlocks []interface{}
				// Include any text content first.
				if textContent, ok := msg.Content.(string); ok && textContent != "" {
					contentBlocks = append(contentBlocks, map[string]interface{}{
						"type": "text",
						"text": textContent,
					})
				}
				for _, tc := range msg.ToolCalls {
					// Parse the arguments string into a raw object.
					var inputObj interface{}
					if err := json.Unmarshal([]byte(tc.Function.Arguments), &inputObj); err != nil {
						inputObj = map[string]interface{}{}
					}
					contentBlocks = append(contentBlocks, map[string]interface{}{
						"type":  "tool_use",
						"id":    tc.ID,
						"name":  tc.Function.Name,
						"input": inputObj,
					})
				}
				anthReq.Messages = append(anthReq.Messages, anthropicMessage{
					Role:    "assistant",
					Content: contentBlocks,
				})
			} else {
				anthReq.Messages = append(anthReq.Messages, anthropicMessage(msg.toAnthropicMessage()))
			}

		case "tool":
			// OpenAI tool result → Anthropic user message with tool_result content.
			toolContent, _ := msg.Content.(string)
			contentBlock := map[string]interface{}{
				"type":        "tool_result",
				"tool_use_id": msg.ToolCallID,
				"content":     toolContent,
			}
			// Merge consecutive tool results into one user message if the last
			// message is already a user message with tool_result content.
			if len(anthReq.Messages) > 0 {
				last := &anthReq.Messages[len(anthReq.Messages)-1]
				if last.Role == "user" {
					if blocks, ok := last.Content.([]interface{}); ok {
						last.Content = append(blocks, contentBlock)
						continue
					}
				}
			}
			anthReq.Messages = append(anthReq.Messages, anthropicMessage{
				Role:    "user",
				Content: []interface{}{contentBlock},
			})

		default:
			anthReq.Messages = append(anthReq.Messages, anthropicMessage{
				Role:    msg.Role,
				Content: translateContentToAnthropic(msg.Content),
			})
		}
	}

	// Add cache_control to the last user/tool message's content so the
	// entire conversation prefix is cached. This is Anthropic's recommended
	// two-breakpoint pattern: system prompt + end of conversation history.
	if mode == CachingAuto {
		injectLastMessageCacheControl(anthReq.Messages, ttl)
	}

	translated, err := json.Marshal(anthReq)
	if err != nil {
		return nil, "", fmt.Errorf("failed to marshal Anthropic request: %w", err)
	}

	return translated, oaiReq.Model, nil
}

// --- Response Translation: Anthropic → OpenAI ---

func (t *AnthropicFormatTranslator) TranslateResponse(body []byte, model string) ([]byte, error) {
	var anthResp anthropicResponse
	if err := json.Unmarshal(body, &anthResp); err != nil {
		return nil, fmt.Errorf("invalid Anthropic response: %w", err)
	}

	info := ParseModelName(model)

	msg := openAIMessage{
		Role:    "assistant",
		Content: extractAnthropicText(anthResp.Content),
	}

	if toolCalls := extractAnthropicToolCalls(anthResp.Content); len(toolCalls) > 0 {
		msg.ToolCalls = toolCalls
	}

	oaiResp := openAIResponse{
		ID:      anthResp.ID,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   info.Display,
		Choices: []openAIChoice{
			{
				Index:        0,
				Message:      msg,
				FinishReason: mapStopReason(anthResp.StopReason),
			},
		},
		Usage: *anthResp.Usage.toOpenAI(),
	}

	return json.Marshal(oaiResp)
}

// --- Streaming Translation: Anthropic SSE → OpenAI SSE ---

// maxStreamPartialLine caps the buffered incomplete SSE line so a misbehaving
// upstream cannot grow StreamState.partial without limit.
const maxStreamPartialLine = 1 << 20

// StreamState carries per-stream data across TranslateStreamChunk calls.
type StreamState struct {
	ID       string
	usage    anthropicUsage
	hasUsage bool
	partial  []byte
	// discarding is set after an oversized line was dropped and stays set
	// until that line's terminating newline arrives.
	discarding bool
	// pendingFinish is set by a message_delta without stop_reason; the
	// finish chunk is then emitted on a later stop_reason or at message_stop.
	pendingFinish bool
}

func (t *AnthropicFormatTranslator) TranslateStreamChunk(data []byte, model string, state *StreamState) ([]byte, error) {
	info := ParseModelName(model)
	var result strings.Builder

	if state == nil {
		state = &StreamState{}
	}

	if state.ID == "" {
		state.ID = "chatcmpl-" + GenerateSpanID()
	}

	if state.discarding {
		nl := bytes.IndexByte(data, '\n')
		if nl < 0 {
			return nil, nil
		}
		data = data[nl+1:]
		state.discarding = false
	}

	// Upstream reads are not aligned to SSE lines, so an incomplete trailing
	// line is kept for the next call. It is copied because the caller reuses
	// its read buffer. Lines longer than maxStreamPartialLine are dropped
	// whole, wherever the read boundaries fall.
	buf := append(state.partial, data...)
	lastNL := bytes.LastIndexByte(buf, '\n')
	if lastNL < 0 {
		state.partial = buf
	} else {
		state.partial = append([]byte(nil), buf[lastNL+1:]...)
	}
	if len(state.partial) > maxStreamPartialLine {
		slog.Debug("dropping oversized SSE line", "bytes", len(state.partial))
		state.partial = nil
		state.discarding = true
	}
	if lastNL < 0 {
		return nil, nil
	}

	for _, line := range strings.Split(string(buf[:lastNL]), "\n") {
		if len(line) > maxStreamPartialLine {
			slog.Debug("dropping oversized SSE line", "bytes", len(line))
			continue
		}
		line = strings.TrimSpace(line)

		// Drop "event:" lines and empty lines — OpenAI SSE doesn't use them.
		if strings.HasPrefix(line, "event:") || line == "" {
			continue
		}

		// Only process "data: " lines.
		if !strings.HasPrefix(line, "data: ") {
			continue
		}

		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			result.WriteString("data: [DONE]\n\n")
			continue
		}

		var chunk map[string]interface{}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue // Skip unparseable chunks.
		}

		chunkType, _ := chunk["type"].(string)
		switch chunkType {
		case "message_start":
			// Prefer the Anthropic message ID for traceability.
			if msgID := getStringField(chunk, "message", "id"); msgID != "" {
				state.ID = msgID
			}
			if msg, ok := chunk["message"].(map[string]interface{}); ok {
				if usage, ok := msg["usage"].(map[string]interface{}); ok {
					state.usage.merge(usage)
					state.hasUsage = true
				}
			}
			oaiChunk := openAIStreamChunk{
				ID:      state.ID,
				Object:  "chat.completion.chunk",
				Created: time.Now().Unix(),
				Model:   info.Display,
				Choices: []openAIStreamChoice{
					{Index: 0, Delta: openAIDelta{Role: "assistant"}},
				},
			}
			b, _ := json.Marshal(oaiChunk)
			result.WriteString("data: " + string(b) + "\n\n")

		case "content_block_delta":
			delta, _ := chunk["delta"].(map[string]interface{})
			deltaType, _ := delta["type"].(string)
			switch deltaType {
			case "text_delta":
				text, _ := delta["text"].(string)
				if text != "" {
					oaiChunk := openAIStreamChunk{
						ID:      state.ID,
						Object:  "chat.completion.chunk",
						Created: time.Now().Unix(),
						Model:   info.Display,
						Choices: []openAIStreamChoice{
							{Index: 0, Delta: openAIDelta{Content: text}},
						},
					}
					b, _ := json.Marshal(oaiChunk)
					result.WriteString("data: " + string(b) + "\n\n")
				}
			case "input_json_delta":
				// Stream tool call arguments as they arrive.
				partialJSON, _ := delta["partial_json"].(string)
				if partialJSON != "" {
					oaiChunk := map[string]interface{}{
						"id":      state.ID,
						"object":  "chat.completion.chunk",
						"created": time.Now().Unix(),
						"model":   info.Display,
						"choices": []map[string]interface{}{
							{
								"index": 0,
								"delta": map[string]interface{}{
									"tool_calls": []map[string]interface{}{
										{
											"index": 0,
											"function": map[string]interface{}{
												"arguments": partialJSON,
											},
										},
									},
								},
							},
						},
					}
					b, _ := json.Marshal(oaiChunk)
					result.WriteString("data: " + string(b) + "\n\n")
				}
			}

		case "content_block_start":
			cb, _ := chunk["content_block"].(map[string]interface{})
			cbType, _ := cb["type"].(string)
			if cbType == "tool_use" {
				toolID, _ := cb["id"].(string)
				toolName, _ := cb["name"].(string)
				oaiChunk := map[string]interface{}{
					"id":      state.ID,
					"object":  "chat.completion.chunk",
					"created": time.Now().Unix(),
					"model":   info.Display,
					"choices": []map[string]interface{}{
						{
							"index": 0,
							"delta": map[string]interface{}{
								"tool_calls": []map[string]interface{}{
									{
										"index": 0,
										"id":    toolID,
										"type":  "function",
										"function": map[string]interface{}{
											"name":      toolName,
											"arguments": "",
										},
									},
								},
							},
						},
					},
				}
				b, _ := json.Marshal(oaiChunk)
				result.WriteString("data: " + string(b) + "\n\n")
			}

		case "message_delta":
			usage, _ := chunk["usage"].(map[string]interface{})
			stopDelta, _ := chunk["delta"].(map[string]interface{})
			sr, _ := stopDelta["stop_reason"].(string)

			if usage != nil {
				state.usage.merge(usage)
				state.hasUsage = true
			}
			// Anthropic may send several message_delta events; only the one
			// carrying stop_reason ends the message.
			if sr == "" {
				state.pendingFinish = true
				continue
			}
			state.pendingFinish = false
			result.WriteString(finishChunk(state, info.Display, sr))

		case "message_stop":
			if state.pendingFinish {
				state.pendingFinish = false
				result.WriteString(finishChunk(state, info.Display, ""))
			}
			result.WriteString("data: [DONE]\n\n")

		case "ping", "content_block_stop":
			// No OpenAI equivalent — skip silently.

		default:
			// Unknown event — skip to avoid breaking clients.
		}
	}

	return []byte(result.String()), nil
}

// finishChunk builds the final OpenAI chunk with the finish reason and the
// usage merged so far.
func finishChunk(state *StreamState, model, stopReason string) string {
	oaiChunk := openAIStreamChunk{
		ID:      state.ID,
		Object:  "chat.completion.chunk",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []openAIStreamChoice{
			{Index: 0, Delta: openAIDelta{}, FinishReason: mapStopReason(stopReason)},
		},
	}
	if state.hasUsage {
		oaiChunk.Usage = state.usage.toOpenAI()
	}
	b, _ := json.Marshal(oaiChunk)
	return "data: " + string(b) + "\n\n"
}

// ====================================================================
// VertexAIPathRewriter — implements PathRewriter
// ====================================================================

// VertexAIPathRewriter rewrites URL paths for Vertex AI's publisher model endpoints.
type VertexAIPathRewriter struct {
	ProjectID string // GCP project ID
	Region    string // GCP region (e.g. "us-central1") — used as default

	// ModelResolver optionally resolves a model name to its provider-specific
	// model ID and region from the catalog. If nil or the lookup returns empty
	// strings, the raw model name and default Region are used.
	ModelResolver func(model string) (providerModelID, region string)
}

func (r *VertexAIPathRewriter) RewritePath(model string, streaming bool) string {
	info := ParseModelName(model)

	// Resolve provider-specific model ID and region from catalog.
	region := r.Region
	vertexModel := info.VertexAI
	if r.ModelResolver != nil {
		// Look up by Display name (base name without date suffix) since the
		// catalog is seeded with base names like "claude-opus-4.7", not
		// "claude-opus-4.7-20250514".
		if pmID, reg := r.ModelResolver(info.Display); pmID != "" || reg != "" {
			if pmID != "" {
				// Re-attach any date suffix from the original model name
				// so ParseModelName produces the correct @version format.
				resolvedModel := pmID
				if matches := dateVersionRe.FindStringSubmatch(model); len(matches) == 2 {
					resolvedModel = pmID + "-" + matches[1]
				}
				vertexModel = ParseModelName(resolvedModel).VertexAI
			}
			if reg != "" {
				region = reg
			}
		}
	}

	method := "rawPredict"
	if streaming {
		method = "streamRawPredict"
	}
	return fmt.Sprintf("/v1/projects/%s/locations/%s/publishers/anthropic/models/%s:%s",
		r.ProjectID, region, vertexModel, method)
}

// ====================================================================
// VertexAIMaaSPathRewriter — implements PathRewriter
// ====================================================================

// VertexAIMaaSPathRewriter rewrites URL paths for any Vertex AI MaaS publisher
// that uses the rawPredict/streamRawPredict pattern (e.g. Mistral).
// Unlike VertexAIPathRewriter (which hardcodes "anthropic"), this takes
// the publisher name as a parameter.
type VertexAIMaaSPathRewriter struct {
	ProjectID string // GCP project ID
	Region    string // GCP region (e.g. "us-central1")
	Publisher string // Vertex AI publisher (e.g. "mistralai")
}

func (r *VertexAIMaaSPathRewriter) RewritePath(model string, streaming bool) string {
	if model == "" {
		return ""
	}
	method := "rawPredict"
	if streaming {
		method = "streamRawPredict"
	}
	return fmt.Sprintf("/v1/projects/%s/locations/%s/publishers/%s/models/%s:%s",
		r.ProjectID, r.Region, r.Publisher, model, method)
}

// ====================================================================
// VertexAIGeminiOAIPathRewriter — implements PathRewriter
// ====================================================================

// VertexAIGeminiOAIPathRewriter rewrites URL paths for Vertex AI's OpenAI-compatible
// Gemini endpoint. The model name is in the request body (not the URL), so this
// returns a static path to the OpenAI-compat endpoint.
type VertexAIGeminiOAIPathRewriter struct {
	ProjectID string // GCP project ID
	Region    string // GCP region (e.g. "us-central1")
}

func (r *VertexAIGeminiOAIPathRewriter) RewritePath(model string, streaming bool) string {
	// Vertex AI's OpenAI-compat endpoint uses a fixed path — model is in the body.
	return fmt.Sprintf("/v1/projects/%s/locations/%s/endpoints/openapi/chat/completions",
		r.ProjectID, r.Region)
}

// ====================================================================
// VertexAIGooglePathRewriter — implements PathRewriter
// ====================================================================

// VertexAIGooglePathRewriter rewrites URL paths for Vertex AI's native Gemini
// publisher endpoint (e.g. publishers/google/models/{model}:generateContent).
type VertexAIGooglePathRewriter struct {
	ProjectID string // GCP project ID
	Region    string // GCP region (e.g. "us-central1")
}

func (r *VertexAIGooglePathRewriter) RewritePath(model string, streaming bool) string {
	method := "generateContent"
	if streaming {
		method = "streamGenerateContent"
	}
	return fmt.Sprintf("/v1/projects/%s/locations/%s/publishers/google/models/%s:%s",
		r.ProjectID, r.Region, model, method)
}

// RewritePathForRequest preserves the Vertex AI v1beta1 version when
// explicitly requested and retains non-generative actions like :countTokens.
func (r *VertexAIGooglePathRewriter) RewritePathForRequest(origPath, model string, streaming bool) string {
	apiVersion := "v1"
	if strings.HasPrefix(origPath, "/v1beta1/") {
		apiVersion = "v1beta1"
	}
	action := "generateContent"
	if strings.HasSuffix(origPath, ":countTokens") {
		action = "countTokens"
	} else if streaming {
		action = "streamGenerateContent"
	}
	return fmt.Sprintf("/%s/projects/%s/locations/%s/publishers/google/models/%s:%s",
		apiVersion, r.ProjectID, r.Region, model, action)
}

// ====================================================================
// Shared types for OpenAI ↔ Anthropic translation
// ====================================================================

// --- OpenAI types ---

type openAIRequest struct {
	Model          string                `json:"model"`
	Messages       []openAIReqMsg        `json:"messages"`
	MaxTokens      int                   `json:"max_tokens,omitempty"`
	Temperature    *float64              `json:"temperature,omitempty"`
	TopP           *float64              `json:"top_p,omitempty"`
	Stream         bool                  `json:"stream,omitempty"`
	Tools          []openAITool          `json:"tools,omitempty"`
	ResponseFormat *openAIResponseFormat `json:"response_format,omitempty"`
}

type openAIResponseFormat struct {
	Type       string                      `json:"type"`
	JSONSchema *openAIResponseFormatSchema `json:"json_schema,omitempty"`
}

type openAIResponseFormatSchema struct {
	Name        string                 `json:"name,omitempty"`
	Description string                 `json:"description,omitempty"`
	Schema      map[string]interface{} `json:"schema,omitempty"`
	Strict      *bool                  `json:"strict,omitempty"`
}

type openAITool struct {
	Type     string          `json:"type"` // "function"
	Function *openAIToolFunc `json:"function,omitempty"`
}

type openAIToolFunc struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	Parameters  interface{} `json:"parameters,omitempty"` // JSON Schema object
}

type openAIToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"` // "function"
	Function openAIToolCallFn `json:"function"`
}

type openAIToolCallFn struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON string
}

type openAIReqMsg struct {
	Role       string           `json:"role"`
	Content    interface{}      `json:"content"`                // string or []content_part
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`   // assistant tool invocations
	ToolCallID string           `json:"tool_call_id,omitempty"` // for role=tool responses
}

// toAnthropicMessage converts a simple (non-tool) OpenAI message to Anthropic format.
func (m openAIReqMsg) toAnthropicMessage() anthropicMessage {
	return anthropicMessage{Role: m.Role, Content: m.Content}
}

type openAIResponse struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []openAIChoice `json:"choices"`
	Usage   openAIUsage    `json:"usage"`
}

type openAIChoice struct {
	Index        int           `json:"index"`
	Message      openAIMessage `json:"message"`
	FinishReason string        `json:"finish_reason"`
}

type openAIMessage struct {
	Role      string           `json:"role"`
	Content   string           `json:"content"`
	ToolCalls []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIUsage struct {
	PromptTokens            int64                         `json:"prompt_tokens"`
	CompletionTokens        int64                         `json:"completion_tokens"`
	TotalTokens             int64                         `json:"total_tokens"`
	PromptTokensDetails     *openAIPromptTokenDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *openAICompletionTokenDetails `json:"completion_tokens_details,omitempty"`
}

type openAIPromptTokenDetails struct {
	CachedTokens int64 `json:"cached_tokens"`
}

type openAICompletionTokenDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

type openAIStreamChunk struct {
	ID      string               `json:"id,omitempty"`
	Object  string               `json:"object"`
	Created int64                `json:"created"`
	Model   string               `json:"model"`
	Choices []openAIStreamChoice `json:"choices"`
	Usage   *openAIUsage         `json:"usage,omitempty"`
}

type openAIStreamChoice struct {
	Index        int         `json:"index"`
	Delta        openAIDelta `json:"delta"`
	FinishReason string      `json:"finish_reason,omitempty"`
}

type openAIDelta struct {
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
}

// --- Anthropic types ---

type anthropicRequest struct {
	Model            string                 `json:"model,omitempty"`
	Messages         []anthropicMessage     `json:"messages"`
	System           interface{}            `json:"system,omitempty"` // string or []content_block with cache_control
	MaxTokens        int                    `json:"max_tokens"`
	Temperature      *float64               `json:"temperature,omitempty"`
	TopP             *float64               `json:"top_p,omitempty"`
	Stream           bool                   `json:"stream,omitempty"`
	AnthropicVersion string                 `json:"anthropic_version,omitempty"`
	Tools            []anthropicTool        `json:"tools,omitempty"`
	OutputConfig     *anthropicOutputConfig `json:"output_config,omitempty"`
}

type anthropicOutputConfig struct {
	Format *anthropicOutputFormat `json:"format,omitempty"`
}

type anthropicOutputFormat struct {
	Type   string                 `json:"type"`
	Schema map[string]interface{} `json:"schema"`
}

// normalizeAnthropicJSONSchema deep-copies a JSON Schema object once and normalizes
// it in place for Anthropic structured outputs: strips $schema/$id, flattens safe
// allOf object compositions, rejects incompatible openness/compositions, and sets
// additionalProperties: false on object schemas.
func normalizeAnthropicJSONSchema(raw map[string]interface{}) (map[string]interface{}, error) {
	if raw == nil {
		return nil, nil
	}
	cloned, ok := cloneJSONValue(raw).(map[string]interface{})
	if !ok {
		return nil, nil
	}

	rootID, _ := cloned["$id"].(string)
	if rootID != "" {
		if err := visitSchemaRefs(cloned, func(holder map[string]interface{}, ref string) error {
			switch {
			case ref == rootID:
				holder["$ref"] = "#"
			case strings.HasPrefix(ref, rootID+"#"):
				holder["$ref"] = strings.TrimPrefix(ref, rootID)
			case !strings.HasPrefix(ref, "#"):
				return fmt.Errorf("unsupported response_format json_schema for Anthropic: root $id cannot be safely removed when non-local $ref %q is present", ref)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	var allRefs []string
	_ = visitSchemaRefs(cloned, func(_ map[string]interface{}, ref string) error {
		allRefs = append(allRefs, ref)
		return nil
	})

	if err := normalizeAnthropicJSONSchemaInPlace(cloned, "#", true, allRefs); err != nil {
		return nil, err
	}
	return cloned, nil
}

func visitSchemaRefs(node map[string]interface{}, fn func(holder map[string]interface{}, ref string) error) error {
	if node == nil {
		return nil
	}
	if ref, ok := node["$ref"].(string); ok && ref != "" {
		if err := fn(node, ref); err != nil {
			return err
		}
	}

	for _, mapKey := range []string{"properties", "$defs", "definitions", "patternProperties", "dependentSchemas"} {
		if m, ok := node[mapKey].(map[string]interface{}); ok {
			for _, v := range m {
				if sub, ok := v.(map[string]interface{}); ok {
					if err := visitSchemaRefs(sub, fn); err != nil {
						return err
					}
				}
			}
		}
	}

	for _, key := range []string{
		"additionalProperties",
		"items",
		"prefixItems",
		"contains",
		"not",
		"if",
		"then",
		"else",
		"propertyNames",
		"unevaluatedProperties",
		"unevaluatedItems",
		"anyOf",
		"oneOf",
		"allOf",
	} {
		switch val := node[key].(type) {
		case map[string]interface{}:
			if err := visitSchemaRefs(val, fn); err != nil {
				return err
			}
		case []interface{}:
			for _, item := range val {
				if sub, ok := item.(map[string]interface{}); ok {
					if err := visitSchemaRefs(sub, fn); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func jsonPointerEscape(s string) string {
	s = strings.ReplaceAll(s, "~", "~0")
	return strings.ReplaceAll(s, "/", "~1")
}

func isJSONSchemaObject(node map[string]interface{}) bool {
	switch t := node["type"].(type) {
	case string:
		if t == "object" {
			return true
		}
	case []interface{}:
		for _, member := range t {
			if s, ok := member.(string); ok && s == "object" {
				return true
			}
		}
	}
	_, hasProps := node["properties"]
	return hasProps
}

func allOfHasObjectBranch(rawAllOf interface{}) bool {
	branches, ok := rawAllOf.([]interface{})
	if !ok {
		return false
	}
	for _, b := range branches {
		if sub, ok := b.(map[string]interface{}); ok && isJSONSchemaObject(sub) {
			return true
		}
	}
	return false
}

func normalizeAnthropicJSONSchemaInPlace(node map[string]interface{}, pointer string, isRoot bool, allRefs []string) error {
	delete(node, "$schema")
	if isRoot {
		delete(node, "$id")
	} else if _, hasID := node["$id"]; hasID {
		if len(allRefs) > 0 {
			return fmt.Errorf("unsupported response_format json_schema for Anthropic: nested $id cannot be safely removed when $ref is present")
		}
		delete(node, "$id")
	}

	for _, mapKey := range []string{"properties", "$defs", "definitions"} {
		if m, ok := node[mapKey].(map[string]interface{}); ok {
			for k, v := range m {
				if sub, ok := v.(map[string]interface{}); ok {
					subPtr := fmt.Sprintf("%s/%s/%s", pointer, jsonPointerEscape(mapKey), jsonPointerEscape(k))
					if err := normalizeAnthropicJSONSchemaInPlace(sub, subPtr, false, allRefs); err != nil {
						return err
					}
					m[k] = sub
				}
			}
		}
	}

	switch items := node["items"].(type) {
	case map[string]interface{}:
		if err := normalizeAnthropicJSONSchemaInPlace(items, pointer+"/items", false, allRefs); err != nil {
			return err
		}
	case []interface{}:
		for i, v := range items {
			if sub, ok := v.(map[string]interface{}); ok {
				if err := normalizeAnthropicJSONSchemaInPlace(sub, fmt.Sprintf("%s/items/%d", pointer, i), false, allRefs); err != nil {
					return err
				}
			}
		}
	}

	for _, comb := range []string{"anyOf", "oneOf"} {
		if arr, ok := node[comb].([]interface{}); ok {
			for i, v := range arr {
				if sub, ok := v.(map[string]interface{}); ok {
					if err := normalizeAnthropicJSONSchemaInPlace(sub, fmt.Sprintf("%s/%s/%d", pointer, comb, i), false, allRefs); err != nil {
						return err
					}
				}
			}
		}
	}

	rawAllOf, hasAll := node["allOf"]
	if !isJSONSchemaObject(node) && (!hasAll || !allOfHasObjectBranch(rawAllOf)) {
		if arr, ok := rawAllOf.([]interface{}); ok {
			for i, v := range arr {
				if sub, ok := v.(map[string]interface{}); ok {
					if err := normalizeAnthropicJSONSchemaInPlace(sub, fmt.Sprintf("%s/allOf/%d", pointer, i), false, allRefs); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}

	parentExplicitClosed := false
	if ap, exists := node["additionalProperties"]; exists {
		b, ok := ap.(bool)
		if !ok || b {
			return fmt.Errorf("unsupported response_format json_schema for Anthropic: object schemas require additionalProperties: false")
		}
		parentExplicitClosed = true
	}

	if _, hasAny := node["anyOf"]; hasAny {
		return fmt.Errorf("unsupported response_format json_schema for Anthropic: object schema with inline anyOf/oneOf cannot be safely closed with additionalProperties: false")
	}
	if _, hasOne := node["oneOf"]; hasOne {
		return fmt.Errorf("unsupported response_format json_schema for Anthropic: object schema with inline anyOf/oneOf cannot be safely closed with additionalProperties: false")
	}
	if _, hasRef := node["$ref"]; hasRef {
		return fmt.Errorf("unsupported response_format json_schema for Anthropic: object schema with sibling $ref cannot be safely closed with additionalProperties: false")
	}
	if hasAll {
		if err := flattenObjectAllOf(node, pointer, rawAllOf, parentExplicitClosed, allRefs); err != nil {
			return err
		}
	}

	node["additionalProperties"] = false
	return nil
}

var allowedAllOfBranchKeys = map[string]bool{
	"type":                 true,
	"properties":           true,
	"required":             true,
	"additionalProperties": true,
	"title":                true,
	"description":          true,
	"$comment":             true,
	"$schema":              true,
	"$id":                  true,
}

func parseObjectOrNullableType(raw interface{}) (hasObject, hasNull, ok bool) {
	switch t := raw.(type) {
	case string:
		switch t {
		case "object":
			return true, false, true
		case "null":
			return false, true, true
		default:
			return false, false, false
		}
	case []interface{}:
		for _, member := range t {
			s, isStr := member.(string)
			if !isStr {
				return false, false, false
			}
			switch s {
			case "object":
				hasObject = true
			case "null":
				hasNull = true
			default:
				return false, false, false
			}
		}
		return hasObject, hasNull, hasObject || hasNull
	default:
		return false, false, false
	}
}

func flattenObjectAllOf(node map[string]interface{}, pointer string, rawAllOf interface{}, parentExplicitClosed bool, allRefs []string) error {
	allOfPrefix := pointer + "/allOf"
	for _, ref := range allRefs {
		if ref == allOfPrefix || strings.HasPrefix(ref, allOfPrefix+"/") {
			return fmt.Errorf("unsupported response_format json_schema for Anthropic: cannot flatten allOf referenced by $ref %q", ref)
		}
	}

	branches, ok := rawAllOf.([]interface{})
	if !ok {
		return fmt.Errorf("unsupported response_format json_schema for Anthropic: allOf must be an array")
	}
	if len(branches) == 0 {
		delete(node, "allOf")
		return nil
	}

	props := make(map[string]interface{})
	parentPropKeys := make(map[string]struct{})
	if existing, exists := node["properties"]; exists {
		existingMap, ok := existing.(map[string]interface{})
		if !ok {
			return fmt.Errorf("unsupported response_format json_schema for Anthropic: properties must be an object")
		}
		for k, v := range existingMap {
			props[k] = v
			parentPropKeys[k] = struct{}{}
		}
	}

	effObject := true
	effNull := true
	hasTypeConstraint := false
	if pt, hasType := node["type"]; hasType {
		pObj, pNull, pOK := parseObjectOrNullableType(pt)
		if !pOK || !pObj {
			return fmt.Errorf("unsupported response_format json_schema for Anthropic: object schema type must be \"object\"")
		}
		hasTypeConstraint = true
		effObject = pObj
		effNull = pNull
	}

	var reqList []interface{}
	reqSeen := make(map[string]struct{})
	if err := appendUniqueRequired(&reqList, reqSeen, node["required"]); err != nil {
		return err
	}

	var closedBranchProps []map[string]struct{}

	for _, rawBranch := range branches {
		branch, ok := rawBranch.(map[string]interface{})
		if !ok {
			return fmt.Errorf("unsupported response_format json_schema for Anthropic: allOf branch must be a schema object")
		}
		branchKeys := make([]string, 0, len(branch))
		for k := range branch {
			branchKeys = append(branchKeys, k)
		}
		sort.Strings(branchKeys)
		for _, k := range branchKeys {
			if !allowedAllOfBranchKeys[k] {
				return fmt.Errorf("unsupported response_format json_schema for Anthropic: allOf branch contains unsupported keyword %q", k)
			}
		}
		if _, hasID := branch["$id"]; hasID && len(allRefs) > 0 {
			return fmt.Errorf("unsupported response_format json_schema for Anthropic: nested $id cannot be safely removed when $ref is present")
		}
		if branchType, hasType := branch["type"]; hasType {
			bObj, bNull, bOK := parseObjectOrNullableType(branchType)
			if !bOK || !bObj {
				return fmt.Errorf("unsupported response_format json_schema for Anthropic: allOf branch type must be \"object\"")
			}
			hasTypeConstraint = true
			effObject = effObject && bObj
			effNull = effNull && bNull
		}
		branchClosed := false
		if ap, exists := branch["additionalProperties"]; exists {
			b, ok := ap.(bool)
			if !ok || b {
				return fmt.Errorf("unsupported response_format json_schema for Anthropic: object schemas require additionalProperties: false")
			}
			branchClosed = true
		}
		thisBranchProps := make(map[string]struct{})
		if branchProps, exists := branch["properties"]; exists {
			pm, ok := branchProps.(map[string]interface{})
			if !ok {
				return fmt.Errorf("unsupported response_format json_schema for Anthropic: allOf branch properties must be an object")
			}
			for k, v := range pm {
				if _, conflict := props[k]; conflict {
					return fmt.Errorf("unsupported response_format json_schema for Anthropic: conflicting property %q in allOf composition", k)
				}
				if sub, ok := v.(map[string]interface{}); ok {
					subPtr := fmt.Sprintf("%s/properties/%s", pointer, jsonPointerEscape(k))
					if err := normalizeAnthropicJSONSchemaInPlace(sub, subPtr, false, allRefs); err != nil {
						return err
					}
					v = sub
				}
				props[k] = v
				thisBranchProps[k] = struct{}{}
			}
		}
		if branchClosed {
			closedBranchProps = append(closedBranchProps, thisBranchProps)
		}
		if err := appendUniqueRequired(&reqList, reqSeen, branch["required"]); err != nil {
			return err
		}
	}

	if !effObject {
		return fmt.Errorf("unsupported response_format json_schema for Anthropic: incompatible object types in allOf composition")
	}
	if hasTypeConstraint {
		if effNull {
			node["type"] = []interface{}{"object", "null"}
		} else {
			node["type"] = "object"
		}
	}
	if parentExplicitClosed {
		for k := range props {
			if _, ok := parentPropKeys[k]; !ok {
				return fmt.Errorf("unsupported response_format json_schema for Anthropic: parent with additionalProperties: false cannot be flattened with additional branch properties")
			}
		}
	}
	for _, bProps := range closedBranchProps {
		for k := range props {
			if _, ok := bProps[k]; !ok {
				return fmt.Errorf("unsupported response_format json_schema for Anthropic: allOf branch with additionalProperties: false cannot be flattened with additional properties")
			}
		}
	}

	if len(props) > 0 {
		node["properties"] = props
	}
	if len(reqList) > 0 {
		node["required"] = reqList
	}
	delete(node, "allOf")
	return nil
}

func appendUniqueRequired(dst *[]interface{}, seen map[string]struct{}, rawReq interface{}) error {
	if rawReq == nil {
		return nil
	}
	arr, ok := rawReq.([]interface{})
	if !ok {
		return fmt.Errorf("unsupported response_format json_schema for Anthropic: required must be an array")
	}
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			return fmt.Errorf("unsupported response_format json_schema for Anthropic: required entries must be strings")
		}
		if _, exists := seen[s]; !exists {
			seen[s] = struct{}{}
			*dst = append(*dst, s)
		}
	}
	return nil
}

func cloneJSONValue(v interface{}) interface{} {
	switch val := v.(type) {
	case map[string]interface{}:
		cp := make(map[string]interface{}, len(val))
		for k, item := range val {
			cp[k] = cloneJSONValue(item)
		}
		return cp
	case []interface{}:
		cp := make([]interface{}, len(val))
		for i, item := range val {
			cp[i] = cloneJSONValue(item)
		}
		return cp
	default:
		return val
	}
}

type anthropicTool struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	InputSchema interface{} `json:"input_schema"` // JSON Schema
}

type anthropicMessage struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"`
}

type anthropicResponse struct {
	ID         string             `json:"id"`
	Type       string             `json:"type"`
	Role       string             `json:"role"`
	Content    []anthropicContent `json:"content"`
	StopReason string             `json:"stop_reason"`
	Usage      anthropicUsage     `json:"usage"`
}

type anthropicContent struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

type anthropicUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

// toOpenAI maps Anthropic usage to OpenAI semantics: Anthropic's input_tokens
// excludes cached tokens, while OpenAI's prompt_tokens includes them and
// reports the cache-read share in prompt_tokens_details.cached_tokens.
func (u anthropicUsage) toOpenAI() *openAIUsage {
	input := max(u.InputTokens, 0)
	output := max(u.OutputTokens, 0)
	cacheRead := max(u.CacheReadInputTokens, 0)
	cacheCreation := max(u.CacheCreationInputTokens, 0)
	prompt := input + cacheRead + cacheCreation
	out := &openAIUsage{
		PromptTokens:     prompt,
		CompletionTokens: output,
		TotalTokens:      prompt + output,
	}
	if cacheRead > 0 {
		out.PromptTokensDetails = &openAIPromptTokenDetails{CachedTokens: cacheRead}
	}
	return out
}

// merge overwrites each count with a positive value from m, matching
// extractAnthropicStreamingCache (last positive value wins). Vertex repeats
// input and cache counts in message_delta, so adding would double count.
func (u *anthropicUsage) merge(m map[string]interface{}) {
	set := func(dst *int64, key string) {
		if v := toInt64(m[key]); v > 0 {
			*dst = v
		}
	}
	set(&u.InputTokens, "input_tokens")
	set(&u.OutputTokens, "output_tokens")
	set(&u.CacheReadInputTokens, "cache_read_input_tokens")
	set(&u.CacheCreationInputTokens, "cache_creation_input_tokens")
}

// --- Helpers ---

// translateContentToAnthropic converts OpenAI message content (string or
// []content_part) to Anthropic format, translating image_url parts to
// Anthropic image blocks.
func translateContentToAnthropic(content interface{}) interface{} {
	switch c := content.(type) {
	case string:
		return c
	case []interface{}:
		var blocks []interface{}
		for _, part := range c {
			partMap, ok := part.(map[string]interface{})
			if !ok {
				blocks = append(blocks, part)
				continue
			}
			partType, _ := partMap["type"].(string)
			switch partType {
			case "image_url":
				block, err := translateImageURLToAnthropic(partMap)
				if err != nil {
					slog.Warn("skipping invalid image_url content part", "error", err)
					continue
				}
				blocks = append(blocks, block)
			default:
				// Pass through text and other types as-is.
				blocks = append(blocks, part)
			}
		}
		return blocks
	default:
		return content
	}
}

// translateImageURLToAnthropic converts an OpenAI image_url content part to
// an Anthropic image content block.
//
// OpenAI format:
//
//	{"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBOR..."}}
//	{"type": "image_url", "image_url": {"url": "https://example.com/img.png"}}
//
// Anthropic format:
//
//	{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "iVBOR..."}}
//	{"type": "image", "source": {"type": "url", "url": "https://example.com/img.png"}}
func translateImageURLToAnthropic(part map[string]interface{}) (map[string]interface{}, error) {
	imgURLObj, ok := part["image_url"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("image_url field is missing or not an object")
	}
	url, _ := imgURLObj["url"].(string)
	if url == "" {
		return nil, fmt.Errorf("image_url.url is empty")
	}

	if strings.HasPrefix(url, "data:") {
		mediaType, data, ok := parseDataURL(url)
		if !ok {
			return nil, fmt.Errorf("failed to parse data URL")
		}
		return map[string]interface{}{
			"type": "image",
			"source": map[string]interface{}{
				"type":       "base64",
				"media_type": mediaType,
				"data":       data,
			},
		}, nil
	}

	// Anthropic does not support URL-based image sources — only base64-encoded
	// data URLs are accepted. Return an error so callers can handle gracefully.
	return nil, fmt.Errorf("anthropic does not support URL image sources (got %q); only base64 data URLs are supported", url)
}

// parseDataURL parses a data URL of the form "data:<mediaType>;base64,<data>"
// and returns the media type and base64-encoded data.
func parseDataURL(url string) (mediaType, data string, ok bool) {
	// Strip "data:" prefix.
	rest := strings.TrimPrefix(url, "data:")

	// Split on ";base64," to get media type and data.
	idx := strings.Index(rest, ";base64,")
	if idx < 0 {
		return "", "", false
	}

	mediaType = rest[:idx]
	// Strip extra MIME parameters (e.g. "image/png;charset=utf-8" → "image/png")
	// since Anthropic expects a clean media type.
	mediaType = strings.SplitN(mediaType, ";", 2)[0]
	data = rest[idx+len(";base64,"):]
	if mediaType == "" || data == "" {
		return "", "", false
	}
	return mediaType, data, true
}

func extractAnthropicText(content []anthropicContent) string {
	var parts []string
	for _, c := range content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "")
}

// extractAnthropicToolCalls converts Anthropic tool_use content blocks into
// OpenAI-format tool calls. The Anthropic "input" (a JSON object) is marshaled
// to a string for the OpenAI "arguments" field.
func extractAnthropicToolCalls(content []anthropicContent) []openAIToolCall {
	var calls []openAIToolCall
	for _, c := range content {
		if c.Type != "tool_use" {
			continue
		}
		args := "{}"
		if len(c.Input) > 0 {
			args = string(c.Input)
		}
		calls = append(calls, openAIToolCall{
			ID:   c.ID,
			Type: "function",
			Function: openAIToolCallFn{
				Name:      c.Name,
				Arguments: args,
			},
		})
	}
	return calls
}

func mapStopReason(reason string) string {
	switch reason {
	case "end_turn":
		return "stop"
	case "max_tokens":
		return "length"
	case "stop_sequence":
		return "stop"
	case "tool_use":
		return "tool_calls"
	default:
		if reason == "" {
			return "stop"
		}
		return reason
	}
}

func getStringField(m map[string]interface{}, keys ...string) string {
	current := m
	for i, key := range keys {
		if i == len(keys)-1 {
			v, _ := current[key].(string)
			return v
		}
		next, ok := current[key].(map[string]interface{})
		if !ok {
			return ""
		}
		current = next
	}
	return ""
}

// injectLastMessageCacheControl adds a cache_control breakpoint to the last
// user-role message in the conversation. This implements Anthropic's
// recommended two-breakpoint pattern:
//
//  1. System prompt (always cached — set above)
//  2. End of conversation history (this function)
//
// Together they cache the entire stable prefix so each new turn only pays
// full price for the latest user message.
func injectLastMessageCacheControl(messages []anthropicMessage, ttl CacheTTL) {
	// Walk backwards to find the last user or tool-result message.
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}

		switch content := messages[i].Content.(type) {
		case string:
			// Simple string content → convert to cached content block.
			messages[i].Content = []interface{}{
				map[string]interface{}{
					"type":          "text",
					"text":          content,
					"cache_control": buildCacheControl(ttl),
				},
			}
		case []interface{}:
			// Array of content blocks → add cache_control to the last block.
			if len(content) > 0 {
				if block, ok := content[len(content)-1].(map[string]interface{}); ok {
					block["cache_control"] = buildCacheControl(ttl)
				}
			}
		}
		return
	}
}
