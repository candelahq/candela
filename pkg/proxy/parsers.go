package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
)

// extractThinking extracts content between <think> tags and returns
// the cleaned content and the extracted thinking/reasoning content.
// Models like DeepSeek R1 wrap chain-of-thought reasoning in <think> tags
// inline in the content field. This function strips those tags and returns
// the reasoning separately for storage in GenAIAttributes.ReasoningContent.
//
// Handles unclosed <think> tags (common when streaming responses are truncated,
// e.g. DeepSeek R1): everything after the unclosed tag is treated as reasoning.
func extractThinking(content string) (cleaned, reasoning string) {
	// Fast path: no think tags at all.
	if !strings.Contains(content, "<think>") {
		return content, ""
	}

	var cleanBuf, thinkBuf strings.Builder
	remaining := content

	for {
		openIdx := strings.Index(remaining, "<think>")
		if openIdx == -1 {
			cleanBuf.WriteString(remaining)
			break
		}
		// Content before <think>
		cleanBuf.WriteString(remaining[:openIdx])
		remaining = remaining[openIdx+len("<think>"):]

		closeIdx := strings.Index(remaining, "</think>")
		if closeIdx == -1 {
			// Unclosed tag — treat rest as reasoning.
			if thinkBuf.Len() > 0 {
				thinkBuf.WriteByte('\n')
			}
			thinkBuf.WriteString(strings.TrimSpace(remaining))
			remaining = ""
			break
		}

		// Matched pair.
		if thinkBuf.Len() > 0 {
			thinkBuf.WriteByte('\n')
		}
		thinkBuf.WriteString(strings.TrimSpace(remaining[:closeIdx]))
		remaining = remaining[closeIdx+len("</think>"):]
	}

	return strings.TrimSpace(cleanBuf.String()), thinkBuf.String()
}

// isReasoningModel returns true if the model is known to use <think> tags.
// This prevents stripping legitimate <think> content from non-reasoning models
// (e.g. a code generation model outputting <think> in example code).
func isReasoningModel(model string) bool {
	model = strings.ToLower(model)
	// Models known to use inline <think> tags.
	reasoningPrefixes := []string{
		"deepseek-r1",
		"deepseek-reasoner",
		"qwq",
		"qwen3", // Qwen3 uses thinking by default
	}
	for _, prefix := range reasoningPrefixes {
		if strings.HasPrefix(model, prefix) || strings.Contains(model, prefix) {
			return true
		}
	}
	return false
}

// NOTE: All cache normalization has been moved to costcalc.Calculator.
// Parsers return RAW token counts; the proxy applies model-aware and
// provider-aware cache discounts at the call site via
// Calculator.NormalizeCachedInput(provider, model, rawInput, cacheRead, cacheCreate).

// ProviderParser extracts LLM request/response data for a specific provider.
// Implement this interface to add support for a new LLM provider.
type ProviderParser interface {
	// IsStreaming returns true if the request body indicates streaming.
	IsStreaming(body []byte) bool

	// ParseRequest extracts the model name and input content from a request body.
	ParseRequest(body []byte) (model, content string)

	// ParseResponse extracts output content and token usage from a standard response.
	ParseResponse(body []byte) (content string, inputTokens, outputTokens int64)

	// ParseStreamingResponse extracts output content and token usage from SSE stream data.
	ParseStreamingResponse(data []byte) (content string, inputTokens, outputTokens int64)
}

// parserRegistry maps provider names to their parsers.
var parserRegistry = map[string]ProviderParser{
	"openai":            &openaiParser{},
	"gemini-oai":        &openaiParser{}, // Gemini OpenAI-compat returns standard OpenAI format.
	"mistral":           &openaiParser{}, // Mistral via Vertex AI rawPredict returns OpenAI format.
	"deepseek":          &openaiParser{}, // DeepSeek R1 via Vertex AI OpenAI-compat (us-central1).
	"deepseek-v3":       &openaiParser{}, // DeepSeek V3.x via Vertex AI OpenAI-compat (global).
	"qwen":              &openaiParser{}, // Qwen via Vertex AI OpenAI-compat endpoint.
	"zai":               &openaiParser{}, // Z.AI GLM via Vertex AI OpenAI-compat endpoint.
	"meta":              &openaiParser{}, // Meta Llama 4 via Vertex AI OpenAI-compat endpoint.
	"xai":               &openaiParser{}, // xAI Grok via Vertex AI OpenAI-compat endpoint.
	"anthropic":         &anthropicParser{},
	"anthropic-direct":  &anthropicParser{}, // Same wire format, just no Vertex AI translation.
	"anthropic-vertex":  &anthropicParser{}, // Native Anthropic format routed via Vertex AI.
	"anthropic-bedrock": &anthropicParser{}, // Same wire format, routed via AWS Bedrock + SigV4.
	"google":            &googleParser{},
	"gemini-vertex":     &googleParser{}, // Native Gemini via Vertex AI — same wire format as google.
}

// getParser returns the parser for a provider, or a no-op fallback.
func getParser(provider string) ProviderParser {
	if p, ok := parserRegistry[provider]; ok {
		return p
	}
	return &fallbackParser{}
}

// ──────────────────────────────────────────
// OpenAI
// ──────────────────────────────────────────

type openaiParser struct{}

func (p *openaiParser) IsStreaming(body []byte) bool {
	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		return false
	}
	v, _ := req["stream"].(bool)
	return v
}

func (p *openaiParser) ParseRequest(body []byte) (model, content string) {
	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", ""
	}
	model, _ = req["model"].(string)
	if messages, ok := req["messages"].([]interface{}); ok {
		b, _ := json.Marshal(messages)
		content = string(b)
	}
	return
}

func (p *openaiParser) ParseResponse(body []byte) (content string, inputTokens, outputTokens int64) {
	var resp map[string]interface{}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", 0, 0
	}

	if usage, ok := resp["usage"].(map[string]interface{}); ok {
		// Return RAW prompt_tokens — cache normalization is applied at
		// the call site via Calculator.NormalizeCachedInput.
		inputTokens = toInt64(usage["prompt_tokens"])
		outputTokens = toInt64(usage["completion_tokens"])
	}
	if choices, ok := resp["choices"].([]interface{}); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]interface{}); ok {
			if msg, ok := choice["message"].(map[string]interface{}); ok {
				content, _ = msg["content"].(string)
			}
		}
	}
	return
}

func (p *openaiParser) ParseStreamingResponse(data []byte) (content string, inputTokens, outputTokens int64) {
	var contentBuilder strings.Builder

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}

		var chunk map[string]interface{}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}

		if choices, ok := chunk["choices"].([]interface{}); ok && len(choices) > 0 {
			if choice, ok := choices[0].(map[string]interface{}); ok {
				if delta, ok := choice["delta"].(map[string]interface{}); ok {
					if c, ok := delta["content"].(string); ok {
						contentBuilder.WriteString(c)
					}
				}
			}
		}
		if usage, ok := chunk["usage"].(map[string]interface{}); ok {
			// Return RAW prompt_tokens — same as ParseResponse.
			inputTokens = toInt64(usage["prompt_tokens"])
			outputTokens = toInt64(usage["completion_tokens"])
		}
	}

	content = contentBuilder.String()
	return
}

// ──────────────────────────────────────────
// Anthropic
// ──────────────────────────────────────────

type anthropicParser struct{}

func (p *anthropicParser) IsStreaming(body []byte) bool {
	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		return false
	}
	v, _ := req["stream"].(bool)
	return v
}

func (p *anthropicParser) ParseRequest(body []byte) (model, content string) {
	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", ""
	}
	model, _ = req["model"].(string)
	if messages, ok := req["messages"].([]interface{}); ok {
		b, _ := json.Marshal(messages)
		content = string(b)
	}
	return
}

func (p *anthropicParser) ParseResponse(body []byte) (content string, inputTokens, outputTokens int64) {
	var resp map[string]interface{}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", 0, 0
	}

	if usage, ok := resp["usage"].(map[string]interface{}); ok {
		// Return RAW input_tokens — cache normalization is applied at
		// the call site via Calculator.NormalizeCachedInput.
		inputTokens = toInt64(usage["input_tokens"])
		outputTokens = toInt64(usage["output_tokens"])
	}
	if contentArr, ok := resp["content"].([]interface{}); ok && len(contentArr) > 0 {
		if block, ok := contentArr[0].(map[string]interface{}); ok {
			content, _ = block["text"].(string)
		}
	}
	return
}

func (p *anthropicParser) ParseStreamingResponse(data []byte) (content string, inputTokens, outputTokens int64) {
	var contentBuilder strings.Builder

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}

		var chunk map[string]interface{}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}

		if delta, ok := chunk["delta"].(map[string]interface{}); ok {
			if text, ok := delta["text"].(string); ok {
				contentBuilder.WriteString(text)
			}
		}
		if usage, ok := chunk["usage"].(map[string]interface{}); ok {
			if v := toInt64(usage["output_tokens"]); v > 0 {
				outputTokens = v
			}
		}
		if msg, ok := chunk["message"].(map[string]interface{}); ok {
			if usage, ok := msg["usage"].(map[string]interface{}); ok {
				// Return RAW input_tokens — same as ParseResponse.
				inputTokens = toInt64(usage["input_tokens"])
			}
		}
	}

	content = contentBuilder.String()
	return
}

// ──────────────────────────────────────────
// Google (Vertex AI / Gemini)
// ──────────────────────────────────────────

type googleParser struct{}

func (p *googleParser) IsStreaming(_ []byte) bool {
	// Google uses a different endpoint for streaming, not a body param.
	return false
}

func (p *googleParser) ParseRequest(body []byte) (model, content string) {
	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", ""
	}
	// Model is in the URL path for Google, not the body.
	if contents, ok := req["contents"].([]interface{}); ok {
		b, _ := json.Marshal(contents)
		content = string(b)
	}
	return
}

func (p *googleParser) ParseResponse(body []byte) (content string, inputTokens, outputTokens int64) {
	var resp map[string]interface{}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", 0, 0
	}

	if meta, ok := resp["usageMetadata"].(map[string]interface{}); ok {
		// Return RAW promptTokenCount — cache normalization is applied at
		// the call site (createSpan/deductBudget) where the model is known,
		// since Gemini 2.5+ and 2.0 have different cache discount rates.
		inputTokens = toInt64(meta["promptTokenCount"])
		// Gemini 2.5 "thinking" models report reasoning tokens separately.
		// These are billed at the output rate but NOT included in candidatesTokenCount.
		// Without this, thinking-heavy responses undercount output by 2-10×.
		outputTokens = toInt64(meta["candidatesTokenCount"]) +
			toInt64(meta["thoughtsTokenCount"])
	}
	if candidates, ok := resp["candidates"].([]interface{}); ok && len(candidates) > 0 {
		if c, ok := candidates[0].(map[string]interface{}); ok {
			if cont, ok := c["content"].(map[string]interface{}); ok {
				if parts, ok := cont["parts"].([]interface{}); ok {
					var b strings.Builder
					for _, p := range parts {
						if part, ok := p.(map[string]interface{}); ok {
							if text, ok := part["text"].(string); ok {
								b.WriteString(text)
							}
						}
					}
					content = b.String()
				}
			}
		}
	}
	return
}

// extractGoogleSSEChunks parses Google Gemini SSE streams (?alt=sse),
// where each event payload is a JSON object prefixed with "data:" and an optional single space.
func extractGoogleSSEChunks(data []byte) []map[string]interface{} {
	if !bytes.Contains(data, []byte("data:")) {
		return nil
	}
	var chunks []map[string]interface{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var chunk map[string]interface{}
		if err := json.Unmarshal([]byte(payload), &chunk); err == nil && chunk != nil {
			chunks = append(chunks, chunk)
		}
	}
	return chunks
}

func accumulateGoogleChunk(chunk map[string]interface{}, contentBuilder *strings.Builder, lastMeta *map[string]interface{}) {
	if meta, ok := chunk["usageMetadata"].(map[string]interface{}); ok {
		*lastMeta = meta
	}
	if candidates, ok := chunk["candidates"].([]interface{}); ok && len(candidates) > 0 {
		if c, ok := candidates[0].(map[string]interface{}); ok {
			if cont, ok := c["content"].(map[string]interface{}); ok {
				if parts, ok := cont["parts"].([]interface{}); ok {
					for _, p := range parts {
						if part, ok := p.(map[string]interface{}); ok {
							if text, ok := part["text"].(string); ok {
								contentBuilder.WriteString(text)
							}
						}
					}
				}
			}
		}
	}
}

func (p *googleParser) ParseStreamingResponse(data []byte) (content string, inputTokens, outputTokens int64) {
	// Google streaming (streamGenerateContent) returns SSE (?alt=sse), a JSON
	// array, or newline-delimited JSON objects. The usage metadata typically
	// appears in the LAST chunk.
	// Try parsing the accumulated data as a single response first (works if
	// only one chunk was buffered), then fall back to SSE / array / NDJSON.
	content, inputTokens, outputTokens = p.ParseResponse(data)
	if inputTokens > 0 || outputTokens > 0 {
		return
	}

	var lastMeta map[string]interface{}
	var contentBuilder strings.Builder

	if sseChunks := extractGoogleSSEChunks(data); len(sseChunks) > 0 {
		for _, chunk := range sseChunks {
			accumulateGoogleChunk(chunk, &contentBuilder, &lastMeta)
		}
	} else {
		// Try as a JSON array of objects.
		var chunks []map[string]interface{}
		if err := json.Unmarshal(data, &chunks); err == nil && len(chunks) > 0 {
			for _, chunk := range chunks {
				accumulateGoogleChunk(chunk, &contentBuilder, &lastMeta)
			}
		} else {
			// Fallback: try json.Decoder for newline-delimited JSON objects.
			dec := json.NewDecoder(bytes.NewReader(data))
			for dec.More() {
				var chunk map[string]interface{}
				if err := dec.Decode(&chunk); err != nil {
					break
				}
				accumulateGoogleChunk(chunk, &contentBuilder, &lastMeta)
			}
		}
	}

	if lastMeta == nil {
		if idx := bytes.LastIndex(data, []byte(`"usageMetadata"`)); idx >= 0 {
			relOpen := bytes.IndexByte(data[idx:], '{')
			if relOpen >= 0 {
				var meta map[string]interface{}
				dec := json.NewDecoder(bytes.NewReader(data[idx+relOpen:]))
				if err := dec.Decode(&meta); err == nil {
					lastMeta = meta
				}
			}
		}
	}

	content = contentBuilder.String()
	if lastMeta != nil {
		// Return RAW promptTokenCount — same rationale as ParseResponse.
		inputTokens = toInt64(lastMeta["promptTokenCount"])
		outputTokens = toInt64(lastMeta["candidatesTokenCount"]) +
			toInt64(lastMeta["thoughtsTokenCount"])
	}
	return
}

// ──────────────────────────────────────────
// Fallback (unknown providers)
// ──────────────────────────────────────────

type fallbackParser struct{}

func (p *fallbackParser) IsStreaming(_ []byte) bool                     { return false }
func (p *fallbackParser) ParseRequest(_ []byte) (string, string)        { return "", "" }
func (p *fallbackParser) ParseResponse(_ []byte) (string, int64, int64) { return "", 0, 0 }
func (p *fallbackParser) ParseStreamingResponse(_ []byte) (string, int64, int64) {
	return "", 0, 0
}

// ──────────────────────────────────────────
// Model extraction from response body
// ──────────────────────────────────────────

// stripPublisherPrefix removes Vertex AI MaaS publisher prefixes from model names.
// e.g. "deepseek-ai/deepseek-v3.2-maas" → "deepseek-v3.2-maas"
func stripPublisherPrefix(model string) string {
	if i := strings.LastIndex(model, "/"); i >= 0 {
		return model[i+1:]
	}
	return model
}

// extractModelFromResponse extracts the model name from a provider's response
// body. This is the primary source for Google (which has modelVersion in the
// response but NOT in the request body), and a fallback for other providers.
func extractModelFromResponse(provider string, body []byte) string {
	var resp map[string]interface{}
	if err := json.Unmarshal(body, &resp); err != nil {
		return ""
	}

	switch provider {
	case "google", "gemini-vertex":
		// Google returns modelVersion at the response top level.
		// e.g. "gemini-2.0-flash-lite-001" or "gemini-2.5-pro-preview-05-06"
		if mv, ok := resp["modelVersion"].(string); ok && mv != "" {
			return mv
		}
	case "openai", "gemini-oai":
		if m, ok := resp["model"].(string); ok && m != "" {
			return m
		}
	case "mistral", "deepseek", "deepseek-v3", "qwen", "zai", "meta", "xai":
		if m, ok := resp["model"].(string); ok && m != "" {
			return stripPublisherPrefix(m)
		}
	case "anthropic", "anthropic-direct", "anthropic-vertex", "anthropic-bedrock":
		if m, ok := resp["model"].(string); ok && m != "" {
			return m
		}
	}
	return ""
}

// extractModelFromStreamingResponse extracts the model name from streaming
// response data. Scans SSE lines for the model field in any chunk.
func extractModelFromStreamingResponse(provider string, data []byte) string {
	switch provider {
	case "google", "gemini-vertex":
		// Google streaming: look for modelVersion in SSE (?alt=sse), JSON array,
		// single JSON object, or raw stream data.
		if sseChunks := extractGoogleSSEChunks(data); len(sseChunks) > 0 {
			for i := len(sseChunks) - 1; i >= 0; i-- {
				if mv, ok := sseChunks[i]["modelVersion"].(string); ok && mv != "" {
					return mv
				}
			}
		}
		// It's typically in the last chunk alongside usageMetadata.
		var arr []map[string]interface{}
		if json.Unmarshal(data, &arr) == nil {
			for _, chunk := range arr {
				if mv, ok := chunk["modelVersion"].(string); ok && mv != "" {
					return mv
				}
			}
		}
		// Try as single JSON object.
		var single map[string]interface{}
		if json.Unmarshal(data, &single) == nil {
			if mv, ok := single["modelVersion"].(string); ok && mv != "" {
				return mv
			}
		}
		// Fallback: scan for "modelVersion": "..." directly in stream data
		if idx := bytes.LastIndex(data, []byte(`"modelVersion"`)); idx >= 0 {
			relColon := bytes.IndexByte(data[idx:], ':')
			if relColon >= 0 {
				rest := bytes.TrimSpace(data[idx+relColon+1:])
				if len(rest) > 0 && rest[0] == '"' {
					endQuote := bytes.IndexByte(rest[1:], '"')
					if endQuote >= 0 {
						return string(rest[1 : 1+endQuote])
					}
				}
			}
		}

	default:
		// OpenAI/Anthropic SSE: scan for "model" in any data line.
		isMaaS := provider == "mistral" || provider == "deepseek" || provider == "deepseek-v3" || provider == "qwen" || provider == "zai" || provider == "meta" || provider == "xai"
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				continue
			}
			var chunk map[string]interface{}
			if json.Unmarshal([]byte(payload), &chunk) == nil {
				if m, ok := chunk["model"].(string); ok && m != "" {
					if isMaaS {
						return stripPublisherPrefix(m)
					}
					return m
				}
			}
		}
	}
	return ""
}

// ──────────────────────────────────────────
// Cache token extraction (all providers)
// ──────────────────────────────────────────

// CacheTokens holds the raw prompt caching breakdown from the provider API.
// These are the unmodified counts — not cost-normalized.
type CacheTokens struct {
	CacheReadTokens     int64
	CacheCreationTokens int64 // Anthropic-only (cache writes); 0 for OpenAI/Google
}

// extractCacheTokens extracts raw cache token counts from a standard response.
func extractCacheTokens(provider string, body []byte) CacheTokens {
	var resp map[string]interface{}
	if err := json.Unmarshal(body, &resp); err != nil {
		return CacheTokens{}
	}

	switch provider {
	case "anthropic", "anthropic-direct", "anthropic-vertex", "anthropic-bedrock":
		if usage, ok := resp["usage"].(map[string]interface{}); ok {
			return CacheTokens{
				CacheReadTokens:     toInt64(usage["cache_read_input_tokens"]),
				CacheCreationTokens: toInt64(usage["cache_creation_input_tokens"]),
			}
		}

	case "openai", "mistral", "deepseek", "deepseek-v3", "qwen", "zai", "meta", "xai":
		// OpenAI reports cached tokens inside usage.prompt_tokens_details.cached_tokens
		if usage, ok := resp["usage"].(map[string]interface{}); ok {
			if details, ok := usage["prompt_tokens_details"].(map[string]interface{}); ok {
				return CacheTokens{
					CacheReadTokens: toInt64(details["cached_tokens"]),
				}
			}
		}

	case "gemini-oai":
		return extractGeminiOAICacheFromMap(resp)

	case "google", "gemini-vertex":
		// Google reports cached tokens in usageMetadata.cachedContentTokenCount
		if meta, ok := resp["usageMetadata"].(map[string]interface{}); ok {
			return CacheTokens{
				CacheReadTokens: toInt64(meta["cachedContentTokenCount"]),
			}
		}
	}

	return CacheTokens{}
}

// extractStreamingCacheTokens extracts raw cache token counts from SSE stream data.
func extractStreamingCacheTokens(provider string, data []byte) CacheTokens {
	switch provider {
	case "anthropic", "anthropic-direct", "anthropic-vertex", "anthropic-bedrock":
		return extractAnthropicStreamingCache(data)

	case "openai", "mistral", "deepseek", "deepseek-v3", "qwen", "zai", "meta", "xai":
		return extractOpenAIStreamingCache(data)

	case "gemini-oai":
		return extractGeminiOAIStreamingCache(data)

	case "google", "gemini-vertex":
		return extractGoogleStreamingCache(data)
	}

	return CacheTokens{}
}

// extractGeminiOAICacheFromMap extracts cached read tokens from a decoded
// Gemini OpenAI-compat response or SSE chunk map. Checks standard OpenAI
// prompt_tokens_details.cached_tokens first, then falls back to Vertex
// OpenAI-compat and Google usageMetadata keys.
func extractGeminiOAICacheFromMap(m map[string]interface{}) CacheTokens {
	if m == nil {
		return CacheTokens{}
	}
	if usage, ok := m["usage"].(map[string]interface{}); ok {
		if details, ok := usage["prompt_tokens_details"].(map[string]interface{}); ok {
			if v := toInt64(details["cached_tokens"]); v > 0 {
				return CacheTokens{CacheReadTokens: v}
			}
		}
		if extra, ok := usage["extra_content"].(map[string]interface{}); ok {
			if googleExtra, ok := extra["google"].(map[string]interface{}); ok {
				for _, key := range []string{"cached_content_token_count", "cachedContentTokenCount"} {
					if v := toInt64(googleExtra[key]); v > 0 {
						return CacheTokens{CacheReadTokens: v}
					}
				}
			}
		}
		for _, key := range []string{"cached_content_token_count", "cachedContentTokenCount"} {
			if v := toInt64(usage[key]); v > 0 {
				return CacheTokens{CacheReadTokens: v}
			}
		}
	}
	if meta, ok := m["usageMetadata"].(map[string]interface{}); ok {
		if v := toInt64(meta["cachedContentTokenCount"]); v > 0 {
			return CacheTokens{CacheReadTokens: v}
		}
	}
	return CacheTokens{}
}

func extractSSECacheTokens(data []byte, extractChunk func(map[string]interface{}) int64) CacheTokens {
	var ct CacheTokens
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var chunk map[string]interface{}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil || chunk == nil {
			continue
		}
		if v := extractChunk(chunk); v > 0 {
			ct.CacheReadTokens = v
		}
	}
	return ct
}

func extractAnthropicStreamingCache(data []byte) CacheTokens {
	var ct CacheTokens
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var chunk map[string]interface{}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil || chunk == nil {
			continue
		}
		// message_start event: cache tokens in chunk.message.usage
		if msg, ok := chunk["message"].(map[string]interface{}); ok {
			if usage, ok := msg["usage"].(map[string]interface{}); ok {
				if v := toInt64(usage["cache_read_input_tokens"]); v > 0 {
					ct.CacheReadTokens = v
				}
				if v := toInt64(usage["cache_creation_input_tokens"]); v > 0 {
					ct.CacheCreationTokens = v
				}
			}
		}
		// message_delta event: cache tokens in chunk.usage (top-level)
		if usage, ok := chunk["usage"].(map[string]interface{}); ok {
			if v := toInt64(usage["cache_read_input_tokens"]); v > 0 {
				ct.CacheReadTokens = v
			}
			if v := toInt64(usage["cache_creation_input_tokens"]); v > 0 {
				ct.CacheCreationTokens = v
			}
		}
	}
	return ct
}

func extractOpenAIStreamingCache(data []byte) CacheTokens {
	return extractSSECacheTokens(data, func(chunk map[string]interface{}) int64 {
		// OpenAI includes usage in the final chunk when stream_options.include_usage is set.
		// Preserve the last positive count so a trailing zero-usage chunk does not overwrite it.
		if usage, ok := chunk["usage"].(map[string]interface{}); ok {
			if details, ok := usage["prompt_tokens_details"].(map[string]interface{}); ok {
				return toInt64(details["cached_tokens"])
			}
		}
		return 0
	})
}

func extractGeminiOAIStreamingCache(data []byte) CacheTokens {
	ct := extractSSECacheTokens(data, func(chunk map[string]interface{}) int64 {
		return extractGeminiOAICacheFromMap(chunk).CacheReadTokens
	})
	if ct.CacheReadTokens == 0 {
		if v := extractGoogleStreamingMetaField(data, "cachedContentTokenCount"); v > 0 {
			ct.CacheReadTokens = v
		}
	}
	return ct
}

func extractGoogleStreamingCache(data []byte) CacheTokens {
	return CacheTokens{
		CacheReadTokens: extractGoogleStreamingMetaField(data, "cachedContentTokenCount"),
	}
}

// extractGoogleStreamingMetaField extracts the last positive integer field from
// Google usageMetadata across SSE, JSON array, NDJSON, and clipped-prefix responses.
func extractGoogleStreamingMetaField(data []byte, field string) int64 {
	var val int64
	structuredOK := false
	if sseChunks := extractGoogleSSEChunks(data); len(sseChunks) > 0 {
		structuredOK = true
		for _, chunk := range sseChunks {
			if meta, ok := chunk["usageMetadata"].(map[string]interface{}); ok {
				if v := toInt64(meta[field]); v > 0 {
					val = v
				}
			}
		}
	} else if trimmed := bytes.TrimSpace(data); bytes.HasPrefix(trimmed, []byte("[")) {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		if tok, err := dec.Token(); err == nil && tok == json.Delim('[') {
			structuredOK = true
			for dec.More() {
				var chunk map[string]interface{}
				if err := dec.Decode(&chunk); err != nil {
					break
				}
				if meta, ok := chunk["usageMetadata"].(map[string]interface{}); ok {
					if v := toInt64(meta[field]); v > 0 {
						val = v
					}
				}
			}
		}
	} else {
		// Fallback: newline-delimited JSON or single response object.
		dec := json.NewDecoder(bytes.NewReader(data))
		decodedCount := 0
		clean := true
		for dec.More() {
			var chunk map[string]interface{}
			if err := dec.Decode(&chunk); err != nil {
				clean = false
				break
			}
			decodedCount++
			if meta, ok := chunk["usageMetadata"].(map[string]interface{}); ok {
				if v := toInt64(meta[field]); v > 0 {
					val = v
				}
			}
		}
		if clean && decodedCount > 0 && len(bytes.TrimSpace(data[int(dec.InputOffset()):])) == 0 {
			structuredOK = true
		}
	}
	if !structuredOK {
		if recovered := extractGoogleClippedTopLevelMetaField(data, field); recovered > 0 {
			val = recovered
		}
	}
	return val
}

func extractGoogleClippedTopLevelMetaField(data []byte, field string) int64 {
	var val int64
	for i := 0; i < len(data); {
		if data[i] != '{' {
			i++
			continue
		}
		// Skip object values following ':' (such as "args": { ... }).
		j := i - 1
		for j >= 0 && (data[j] == ' ' || data[j] == '\t' || data[j] == '\r' || data[j] == '\n') {
			j--
		}
		if j >= 0 && data[j] == ':' {
			i++
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(data[i:]))
		var chunk map[string]interface{}
		if err := dec.Decode(&chunk); err != nil || chunk == nil {
			i++
			continue
		}
		consumed := int(dec.InputOffset())
		if consumed <= 0 {
			i++
			continue
		}
		if isTopLevelChunkSuffix(data[i+consumed:]) {
			if meta, ok := chunk["usageMetadata"].(map[string]interface{}); ok {
				if v := toInt64(meta[field]); v > 0 {
					val = v
				}
			}
			i += consumed
			// Once synchronized at top-level, decode all remaining sibling chunks in O(N).
			for i < len(data) {
				for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\r' || data[i] == '\n' || data[i] == ',') {
					i++
				}
				if i >= len(data) || data[i] == ']' || data[i] != '{' {
					break
				}
				nextDec := json.NewDecoder(bytes.NewReader(data[i:]))
				var nextChunk map[string]interface{}
				if err := nextDec.Decode(&nextChunk); err != nil || nextChunk == nil {
					break
				}
				nextConsumed := int(nextDec.InputOffset())
				if nextConsumed <= 0 {
					break
				}
				if meta, ok := nextChunk["usageMetadata"].(map[string]interface{}); ok {
					if v := toInt64(meta[field]); v > 0 {
						val = v
					}
				}
				i += nextConsumed
			}
			break
		}
		i += consumed
	}
	return val
}

func isTopLevelChunkSuffix(suffix []byte) bool {
	depth := 0
	inString := false
	escaped := false
	for _, b := range suffix {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
				continue
			}
			if b == '"' {
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return true
}

// extractThinkingTokens extracts reasoning/thinking token counts from a
// standard (non-streaming) JSON response body. The returned count is a subset
// of outputTokens.
func extractThinkingTokens(provider string, body []byte) int64 {
	var resp map[string]interface{}
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0
	}

	switch provider {
	case "openai", "gemini-oai", "mistral", "deepseek", "deepseek-v3", "qwen", "zai", "meta", "xai":
		if usage, ok := resp["usage"].(map[string]interface{}); ok {
			if details, ok := usage["completion_tokens_details"].(map[string]interface{}); ok {
				return max(toInt64(details["reasoning_tokens"]), 0)
			}
		}
	case "google", "gemini-vertex":
		if meta, ok := resp["usageMetadata"].(map[string]interface{}); ok {
			return max(toInt64(meta["thoughtsTokenCount"]), 0)
		}
	}
	return 0
}

// extractStreamingThinkingTokens extracts reasoning/thinking token counts from
// accumulated SSE or JSON stream data.
func extractStreamingThinkingTokens(provider string, data []byte) int64 {
	switch provider {
	case "openai", "gemini-oai", "mistral", "deepseek", "deepseek-v3", "qwen", "zai", "meta", "xai":
		var thinking int64
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				continue
			}
			var chunk map[string]interface{}
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				continue
			}
			if usage, ok := chunk["usage"].(map[string]interface{}); ok {
				if details, ok := usage["completion_tokens_details"].(map[string]interface{}); ok {
					if v := toInt64(details["reasoning_tokens"]); v > 0 {
						thinking = v
					}
				}
			}
		}
		return thinking
	case "google", "gemini-vertex":
		return extractGoogleStreamingMetaField(data, "thoughtsTokenCount")
	}
	return 0
}

// injectStreamUsageOption ensures "stream_options": {"include_usage": true} is
// present in an OpenAI-format request body. Without this, OpenAI and Gemini-OAI
// streaming responses omit usage data from the final SSE chunk, making token
// counting impossible for streaming requests.
//
// This is a no-op if stream_options is already set or if the body is not valid JSON.
func injectStreamUsageOption(provider string, body []byte) []byte {
	switch provider {
	case "openai", "gemini-oai", "mistral", "deepseek", "deepseek-v3", "qwen", "zai", "meta", "xai":
		// Only inject for OpenAI-compatible providers.
	default:
		return body
	}

	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		return body // Not valid JSON — pass through unchanged.
	}

	// Don't override if the client already set stream_options.
	if _, exists := req["stream_options"]; exists {
		return body
	}

	req["stream_options"] = map[string]interface{}{
		"include_usage": true,
	}

	modified, err := json.Marshal(req)
	if err != nil {
		return body // Marshal failed — pass through unchanged.
	}
	return modified
}

// isAnthropicProvider returns true if the provider name corresponds to an
// Anthropic provider (direct, vertex, or canonical). Used to restrict
// Anthropic-specific processing (like cache TTL body inspection) to only
// relevant traffic, avoiding unnecessary overhead for other providers.
func isAnthropicProvider(provider string) bool {
	switch provider {
	case "anthropic", "anthropic-direct", "anthropic-vertex", "anthropic-bedrock":
		return true
	default:
		return strings.HasPrefix(provider, "anthropic-")
	}
}

// extractAnthropicCacheTTL inspects an Anthropic request body for cache_control
// blocks that specify a 1-hour TTL. Returns true if ANY content block in the
// system prompt or messages contains {"cache_control": {"ttl": "1h"}}.
//
// This is used for passthrough Anthropic routes (anthropic-direct,
// anthropic-vertex) where the client sets cache_control directly — the proxy
// doesn't inject it via FormatTranslator and thus has no TTL state.
//
// For translated requests (OpenAI → Anthropic), the proxy already knows the
// TTL from the AnthropicFormatTranslator config.
func extractAnthropicCacheTTL(body []byte) bool {
	// Fast-path: skip full JSON parsing if the body doesn't contain "ttl"
	// at all. This avoids expensive unmarshal for the common case where no
	// extended TTL is set.
	if !bytes.Contains(body, []byte(`"ttl"`)) {
		return false
	}

	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		return false
	}

	// Check system prompt (can be string or []content_block).
	if sys, ok := req["system"].([]interface{}); ok {
		for _, block := range sys {
			if hasCacheTTL1h(block) {
				return true
			}
		}
	}

	// Check messages[].content blocks.
	if messages, ok := req["messages"].([]interface{}); ok {
		for _, msg := range messages {
			msgMap, ok := msg.(map[string]interface{})
			if !ok {
				continue
			}
			if content, ok := msgMap["content"].([]interface{}); ok {
				for _, block := range content {
					if hasCacheTTL1h(block) {
						return true
					}
				}
			}
		}
	}

	return false
}

// hasCacheTTL1h checks if a content block has cache_control with ttl "1h".
func hasCacheTTL1h(block interface{}) bool {
	blockMap, ok := block.(map[string]interface{})
	if !ok {
		return false
	}
	cc, ok := blockMap["cache_control"].(map[string]interface{})
	if !ok {
		return false
	}
	ttl, _ := cc["ttl"].(string)
	return ttl == "1h"
}
