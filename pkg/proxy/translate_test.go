package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// ====================================================================
// Model Name Parsing
// ====================================================================

func TestParseModelName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantVAI  string
		wantDisp string
	}{
		{
			name:     "claude-sonnet-4",
			input:    "claude-sonnet-4-20250514",
			wantVAI:  "claude-sonnet-4@20250514",
			wantDisp: "claude-sonnet-4",
		},
		{
			name:     "claude-opus-4",
			input:    "claude-opus-4-20250514",
			wantVAI:  "claude-opus-4@20250514",
			wantDisp: "claude-opus-4",
		},
		{
			name:     "claude-3-5-sonnet",
			input:    "claude-3-5-sonnet-20241022",
			wantVAI:  "claude-3-5-sonnet@20241022",
			wantDisp: "claude-3-5-sonnet",
		},
		{
			name:     "claude-3-5-haiku",
			input:    "claude-3-5-haiku-20241022",
			wantVAI:  "claude-3-5-haiku@20241022",
			wantDisp: "claude-3-5-haiku",
		},
		{
			name:     "no date suffix",
			input:    "claude-instant",
			wantVAI:  "claude-instant",
			wantDisp: "claude-instant",
		},
		{
			name:     "already has @version",
			input:    "claude-3-5-sonnet@20241022",
			wantVAI:  "claude-3-5-sonnet@20241022",
			wantDisp: "claude-3-5-sonnet@20241022",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := ParseModelName(tt.input)
			if info.Raw != tt.input {
				t.Errorf("Raw = %q, want %q", info.Raw, tt.input)
			}
			if info.VertexAI != tt.wantVAI {
				t.Errorf("VertexAI = %q, want %q", info.VertexAI, tt.wantVAI)
			}
			if info.Display != tt.wantDisp {
				t.Errorf("Display = %q, want %q", info.Display, tt.wantDisp)
			}
		})
	}
}

// ====================================================================
// Request Translation: OpenAI → Anthropic
// ====================================================================

func TestTranslateRequest_Basic(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "user", "content": "Hello"}
		],
		"max_tokens": 1024
	}`

	translated, model, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	if model != "claude-sonnet-4-20250514" {
		t.Errorf("model = %q, want claude-sonnet-4-20250514", model)
	}

	var result anthropicRequest
	if err := json.Unmarshal(translated, &result); err != nil {
		t.Fatalf("failed to parse translated body: %v", err)
	}

	// Model should NOT be in the body — Vertex AI gets it from the URL path.
	if result.Model != "" {
		t.Errorf("anthropic model should be empty (Vertex AI uses URL), got %q", result.Model)
	}
	if result.MaxTokens != 1024 {
		t.Errorf("max_tokens = %d, want 1024", result.MaxTokens)
	}
	if result.AnthropicVersion != "vertex-2023-10-16" {
		t.Errorf("anthropic_version = %q", result.AnthropicVersion)
	}
	if len(result.Messages) != 1 {
		t.Fatalf("messages len = %d, want 1", len(result.Messages))
	}
	if result.Messages[0].Role != "user" {
		t.Errorf("message role = %q", result.Messages[0].Role)
	}
}

func TestTranslateRequest_SystemMessage_CachingOff(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	translator.SetCachingMode(CachingOff)

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "system", "content": "You are a helpful assistant."},
			{"role": "user", "content": "Hello"}
		]
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	var result anthropicRequest
	if err := json.Unmarshal(translated, &result); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	// With CachingOff, system should be a plain string.
	sysStr, ok := result.System.(string)
	if !ok {
		t.Fatalf("system should be a string when CachingOff, got %T", result.System)
	}
	if sysStr != "You are a helpful assistant." {
		t.Errorf("system = %q, want 'You are a helpful assistant.'", sysStr)
	}
	// System message should NOT appear in messages array.
	if len(result.Messages) != 1 {
		t.Errorf("messages len = %d, want 1 (system extracted)", len(result.Messages))
	}
}

func TestTranslateRequest_PromptCaching(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "system", "content": "You are a helpful assistant."},
			{"role": "user", "content": "Hello"},
			{"role": "assistant", "content": "Hi there!"},
			{"role": "user", "content": "How are you?"}
		]
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	// Parse as raw JSON to inspect cache_control injection.
	var raw map[string]interface{}
	if err := json.Unmarshal(translated, &raw); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	// System should be a content block array with cache_control.
	sysBlocks, ok := raw["system"].([]interface{})
	if !ok {
		t.Fatalf("system should be []interface{} with caching enabled (default), got %T", raw["system"])
	}
	if len(sysBlocks) != 1 {
		t.Fatalf("system blocks = %d, want 1", len(sysBlocks))
	}
	sysBlock := sysBlocks[0].(map[string]interface{})
	if sysBlock["type"] != "text" {
		t.Errorf("system block type = %v, want text", sysBlock["type"])
	}
	if sysBlock["text"] != "You are a helpful assistant." {
		t.Errorf("system block text = %v", sysBlock["text"])
	}
	cc, ok := sysBlock["cache_control"].(map[string]interface{})
	if !ok {
		t.Fatal("system block missing cache_control")
	}
	if cc["type"] != "ephemeral" {
		t.Errorf("cache_control type = %v, want ephemeral", cc["type"])
	}

	// Last user message should have cache_control on its content.
	messages := raw["messages"].([]interface{})
	lastMsg := messages[len(messages)-1].(map[string]interface{})
	lastContent := lastMsg["content"].([]interface{})
	lastBlock := lastContent[len(lastContent)-1].(map[string]interface{})
	msgCC, ok := lastBlock["cache_control"].(map[string]interface{})
	if !ok {
		t.Fatal("last user message missing cache_control")
	}
	if msgCC["type"] != "ephemeral" {
		t.Errorf("last message cache_control type = %v, want ephemeral", msgCC["type"])
	}
}

func TestTranslateRequest_SystemMessageArray(t *testing.T) {
	// OpenAI allows system content as an array of content blocks.
	translator := &AnthropicFormatTranslator{}

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "system", "content": [
				{"type": "text", "text": "You are a helpful assistant."},
				{"type": "text", "text": "Always be concise."}
			]},
			{"role": "user", "content": "Hello"}
		]
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(translated, &raw); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	// System should be passed through as an array of content blocks.
	sysBlocks, ok := raw["system"].([]interface{})
	if !ok {
		t.Fatalf("system should be []interface{} for array input, got %T", raw["system"])
	}
	if len(sysBlocks) != 2 {
		t.Fatalf("system blocks = %d, want 2", len(sysBlocks))
	}

	// Messages should not contain the system message.
	messages := raw["messages"].([]interface{})
	if len(messages) != 1 {
		t.Errorf("messages len = %d, want 1 (system extracted)", len(messages))
	}
}

func TestTranslateRequest_SystemMessageArrayWithCaching(t *testing.T) {
	// Array system content should add cache_control to last block by default.
	translator := &AnthropicFormatTranslator{}

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "system", "content": [
				{"type": "text", "text": "You are a helpful assistant."},
				{"type": "text", "text": "Always be concise."}
			]},
			{"role": "user", "content": "Hello"}
		]
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(translated, &raw); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	sysBlocks, ok := raw["system"].([]interface{})
	if !ok {
		t.Fatalf("system should be []interface{}, got %T", raw["system"])
	}
	if len(sysBlocks) != 2 {
		t.Fatalf("system blocks = %d, want 2", len(sysBlocks))
	}

	// First block should NOT have cache_control.
	firstBlock := sysBlocks[0].(map[string]interface{})
	if _, hasCc := firstBlock["cache_control"]; hasCc {
		t.Error("first block should not have cache_control")
	}

	// Last block should have cache_control.
	lastBlock := sysBlocks[1].(map[string]interface{})
	cc, ok := lastBlock["cache_control"].(map[string]interface{})
	if !ok {
		t.Fatal("last system block missing cache_control")
	}
	if cc["type"] != "ephemeral" {
		t.Errorf("cache_control type = %v, want ephemeral", cc["type"])
	}
}

func TestTranslateRequest_CachingSystemOnly(t *testing.T) {
	// system-only mode: system prompt gets cache_control, but last user message does NOT.
	translator := &AnthropicFormatTranslator{}
	translator.SetCachingMode(CachingSystemOnly)

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "system", "content": "You are a helpful assistant."},
			{"role": "user", "content": "Hello"},
			{"role": "assistant", "content": "Hi there!"},
			{"role": "user", "content": "How are you?"}
		]
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(translated, &raw); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	// System should have cache_control.
	sysBlocks, ok := raw["system"].([]interface{})
	if !ok {
		t.Fatalf("system should be []interface{} with CachingSystemOnly, got %T", raw["system"])
	}
	sysBlock := sysBlocks[0].(map[string]interface{})
	if _, hasCc := sysBlock["cache_control"]; !hasCc {
		t.Fatal("system block should have cache_control in system-only mode")
	}

	// Last user message should NOT have cache_control.
	messages := raw["messages"].([]interface{})
	lastMsg := messages[len(messages)-1].(map[string]interface{})
	lastContent, ok := lastMsg["content"].([]interface{})
	if ok {
		lastBlock := lastContent[len(lastContent)-1].(map[string]interface{})
		if _, hasCc := lastBlock["cache_control"]; hasCc {
			t.Error("last user message should NOT have cache_control in system-only mode")
		}
	}
}

func TestParseCachingMode(t *testing.T) {
	tests := []struct {
		input string
		want  CachingMode
	}{
		{"auto", CachingAuto},
		{"Auto", CachingAuto},
		{"AUTO", CachingAuto},
		{"true", CachingAuto},
		{"1", CachingAuto},
		{"system-only", CachingSystemOnly},
		{"system_only", CachingSystemOnly},
		{"system", CachingSystemOnly},
		{"off", CachingOff},
		{"false", CachingOff},
		{"0", CachingOff},
		{"", CachingOff},
		{"unknown", CachingOff},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := ParseCachingMode(tt.input)
			if got != tt.want {
				t.Errorf("ParseCachingMode(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestTranslateRequest_DefaultMaxTokens(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [{"role": "user", "content": "Hi"}]
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	var result anthropicRequest
	if err := json.Unmarshal(translated, &result); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if result.MaxTokens != 4096 {
		t.Errorf("max_tokens = %d, want 4096 (default)", result.MaxTokens)
	}
}

func TestTranslateRequest_Stream(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [{"role": "user", "content": "Hi"}],
		"stream": true
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	var result anthropicRequest
	if err := json.Unmarshal(translated, &result); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if !result.Stream {
		t.Error("stream should be true")
	}
}

// ====================================================================
// Multi-modal Image Translation: OpenAI → Anthropic
// ====================================================================

func TestTranslateRequest_ImageBase64(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	translator.SetCachingMode(CachingOff)

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "user", "content": [
				{"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBORw0KGgo="}}
			]}
		]
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(translated, &raw); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	messages := raw["messages"].([]interface{})
	if len(messages) != 1 {
		t.Fatalf("messages len = %d, want 1", len(messages))
	}

	msg := messages[0].(map[string]interface{})
	content := msg["content"].([]interface{})
	if len(content) != 1 {
		t.Fatalf("content len = %d, want 1", len(content))
	}

	block := content[0].(map[string]interface{})
	if block["type"] != "image" {
		t.Errorf("type = %v, want image", block["type"])
	}

	source := block["source"].(map[string]interface{})
	if source["type"] != "base64" {
		t.Errorf("source.type = %v, want base64", source["type"])
	}
	if source["media_type"] != "image/png" {
		t.Errorf("source.media_type = %v, want image/png", source["media_type"])
	}
	if source["data"] != "iVBORw0KGgo=" {
		t.Errorf("source.data = %v, want iVBORw0KGgo=", source["data"])
	}
}

func TestTranslateRequest_ImageURL(t *testing.T) {
	// Anthropic does not support URL-based image sources — only base64 data
	// URLs are accepted. URL image_url parts should be skipped with a warning.
	translator := &AnthropicFormatTranslator{}
	translator.SetCachingMode(CachingOff)

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "user", "content": [
				{"type": "image_url", "image_url": {"url": "https://example.com/photo.jpg"}}
			]}
		]
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(translated, &raw); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	messages := raw["messages"].([]interface{})
	msg := messages[0].(map[string]interface{})
	content, _ := msg["content"].([]interface{})
	if len(content) != 0 {
		t.Fatalf("content len = %d, want 0 (URL image sources are not supported by Anthropic)", len(content))
	}
}

func TestTranslateRequest_MixedTextAndImage(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	translator.SetCachingMode(CachingOff)

	body := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "What is in this image?"},
				{"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,/9j/4AAQ=="}}
			]}
		]
	}`

	translated, _, err := translator.TranslateRequest([]byte(body))
	if err != nil {
		t.Fatalf("TranslateRequest failed: %v", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(translated, &raw); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	messages := raw["messages"].([]interface{})
	msg := messages[0].(map[string]interface{})
	content := msg["content"].([]interface{})
	if len(content) != 2 {
		t.Fatalf("content len = %d, want 2", len(content))
	}

	// First block: text (passed through as-is).
	textBlock := content[0].(map[string]interface{})
	if textBlock["type"] != "text" {
		t.Errorf("content[0].type = %v, want text", textBlock["type"])
	}
	if textBlock["text"] != "What is in this image?" {
		t.Errorf("content[0].text = %v, want 'What is in this image?'", textBlock["text"])
	}

	// Second block: image (translated from image_url).
	imgBlock := content[1].(map[string]interface{})
	if imgBlock["type"] != "image" {
		t.Errorf("content[1].type = %v, want image", imgBlock["type"])
	}

	source := imgBlock["source"].(map[string]interface{})
	if source["type"] != "base64" {
		t.Errorf("source.type = %v, want base64", source["type"])
	}
	if source["media_type"] != "image/jpeg" {
		t.Errorf("source.media_type = %v, want image/jpeg", source["media_type"])
	}
	if source["data"] != "/9j/4AAQ==" {
		t.Errorf("source.data = %v, want /9j/4AAQ==", source["data"])
	}
}

// ====================================================================
// Response Translation: Anthropic → OpenAI
// ====================================================================

func TestTranslateResponse_Standard(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	anthResp := `{
		"id": "msg_123",
		"type": "message",
		"role": "assistant",
		"content": [{"type": "text", "text": "Hello! How can I help?"}],
		"stop_reason": "end_turn",
		"usage": {"input_tokens": 10, "output_tokens": 8}
	}`

	translated, err := translator.TranslateResponse([]byte(anthResp), "claude-sonnet-4-20250514")
	if err != nil {
		t.Fatalf("TranslateResponse failed: %v", err)
	}

	var result openAIResponse
	if err := json.Unmarshal(translated, &result); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if result.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", result.Object)
	}
	// Should use clean display name.
	if result.Model != "claude-sonnet-4" {
		t.Errorf("model = %q, want claude-sonnet-4 (cleaned)", result.Model)
	}
	if len(result.Choices) != 1 {
		t.Fatalf("choices len = %d, want 1", len(result.Choices))
	}
	if result.Choices[0].Message.Content != "Hello! How can I help?" {
		t.Errorf("content = %q", result.Choices[0].Message.Content)
	}
	if result.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop", result.Choices[0].FinishReason)
	}
	if result.Usage.PromptTokens != 10 {
		t.Errorf("prompt_tokens = %d, want 10", result.Usage.PromptTokens)
	}
	if result.Usage.CompletionTokens != 8 {
		t.Errorf("completion_tokens = %d, want 8", result.Usage.CompletionTokens)
	}
	if result.Usage.TotalTokens != 18 {
		t.Errorf("total_tokens = %d, want 18", result.Usage.TotalTokens)
	}
	if result.Usage.PromptTokensDetails != nil {
		t.Errorf("prompt_tokens_details = %+v, want nil", result.Usage.PromptTokensDetails)
	}
}

func TestTranslateResponse_MaxTokensStop(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	anthResp := `{
		"id": "msg_456",
		"type": "message",
		"role": "assistant",
		"content": [{"type": "text", "text": "truncated output"}],
		"stop_reason": "max_tokens",
		"usage": {"input_tokens": 5, "output_tokens": 100}
	}`

	translated, err := translator.TranslateResponse([]byte(anthResp), "claude-3-5-sonnet-20241022")
	if err != nil {
		t.Fatalf("TranslateResponse failed: %v", err)
	}

	var result openAIResponse
	if err := json.Unmarshal(translated, &result); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if result.Choices[0].FinishReason != "length" {
		t.Errorf("finish_reason = %q, want length", result.Choices[0].FinishReason)
	}
	if result.Model != "claude-3-5-sonnet" {
		t.Errorf("model = %q, want claude-3-5-sonnet", result.Model)
	}
}

func TestTranslateResponse_ToolUse(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	anthResp := `{
		"id": "msg_123",
		"type": "message",
		"role": "assistant",
		"content": [
			{"type": "text", "text": "I'll look that up."},
			{"type": "tool_use", "id": "toolu_abc", "name": "get_weather", "input": {"location": "San Francisco"}}
		],
		"model": "claude-sonnet-4-20250514",
		"stop_reason": "tool_use",
		"usage": {"input_tokens": 100, "output_tokens": 50}
	}`

	translated, err := translator.TranslateResponse([]byte(anthResp), "claude-sonnet-4-20250514")
	if err != nil {
		t.Fatalf("TranslateResponse failed: %v", err)
	}

	var result openAIResponse
	if err := json.Unmarshal(translated, &result); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if len(result.Choices) != 1 {
		t.Fatalf("choices len = %d, want 1", len(result.Choices))
	}
	choice := result.Choices[0]

	// Text content should still be extracted.
	if choice.Message.Content != "I'll look that up." {
		t.Errorf("content = %q, want %q", choice.Message.Content, "I'll look that up.")
	}

	// Tool calls should be populated.
	if len(choice.Message.ToolCalls) != 1 {
		t.Fatalf("tool_calls len = %d, want 1", len(choice.Message.ToolCalls))
	}
	tc := choice.Message.ToolCalls[0]

	if tc.ID != "toolu_abc" {
		t.Errorf("tool_call id = %q, want %q", tc.ID, "toolu_abc")
	}
	if tc.Type != "function" {
		t.Errorf("tool_call type = %q, want %q", tc.Type, "function")
	}
	if tc.Function.Name != "get_weather" {
		t.Errorf("tool_call function.name = %q, want %q", tc.Function.Name, "get_weather")
	}

	// Arguments must be a valid JSON string containing the input.
	var args map[string]interface{}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		t.Fatalf("tool_call function.arguments is not valid JSON: %v", err)
	}
	if loc, ok := args["location"].(string); !ok || loc != "San Francisco" {
		t.Errorf("tool_call arguments location = %v, want %q", args["location"], "San Francisco")
	}

	// Anthropic "tool_use" stop_reason maps to OpenAI "tool_calls" finish_reason.
	if choice.FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want %q", choice.FinishReason, "tool_calls")
	}

	if result.Usage.PromptTokens != 100 {
		t.Errorf("prompt_tokens = %d, want 100", result.Usage.PromptTokens)
	}
	if result.Usage.CompletionTokens != 50 {
		t.Errorf("completion_tokens = %d, want 50", result.Usage.CompletionTokens)
	}
	if result.Usage.PromptTokensDetails != nil {
		t.Errorf("prompt_tokens_details = %+v, want nil", result.Usage.PromptTokensDetails)
	}
}

func TestTranslateResponse_ToolUseOnly(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	// Response with only tool_use blocks, no text content.
	anthResp := `{
		"id": "msg_456",
		"type": "message",
		"role": "assistant",
		"content": [
			{"type": "tool_use", "id": "toolu_001", "name": "search", "input": {"query": "weather"}},
			{"type": "tool_use", "id": "toolu_002", "name": "calendar", "input": {"date": "2025-01-01"}}
		],
		"stop_reason": "tool_use",
		"usage": {"input_tokens": 20, "output_tokens": 30}
	}`

	translated, err := translator.TranslateResponse([]byte(anthResp), "claude-sonnet-4-20250514")
	if err != nil {
		t.Fatalf("TranslateResponse failed: %v", err)
	}

	var result openAIResponse
	if err := json.Unmarshal(translated, &result); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if len(result.Choices) != 1 {
		t.Fatalf("choices len = %d, want 1", len(result.Choices))
	}
	choice := result.Choices[0]

	// No text content — should be empty string.
	if choice.Message.Content != "" {
		t.Errorf("content = %q, want empty string", choice.Message.Content)
	}

	// Should have 2 tool calls.
	if len(choice.Message.ToolCalls) != 2 {
		t.Fatalf("tool_calls len = %d, want 2", len(choice.Message.ToolCalls))
	}

	// Verify first tool call.
	tc0 := choice.Message.ToolCalls[0]
	if tc0.ID != "toolu_001" {
		t.Errorf("tool_calls[0].id = %q, want %q", tc0.ID, "toolu_001")
	}
	if tc0.Function.Name != "search" {
		t.Errorf("tool_calls[0].function.name = %q, want %q", tc0.Function.Name, "search")
	}
	var args0 map[string]interface{}
	if err := json.Unmarshal([]byte(tc0.Function.Arguments), &args0); err != nil {
		t.Fatalf("tool_calls[0].function.arguments is not valid JSON: %v", err)
	}
	if q, ok := args0["query"].(string); !ok || q != "weather" {
		t.Errorf("tool_calls[0] arguments query = %v, want %q", args0["query"], "weather")
	}

	// Verify second tool call.
	tc1 := choice.Message.ToolCalls[1]
	if tc1.ID != "toolu_002" {
		t.Errorf("tool_calls[1].id = %q, want %q", tc1.ID, "toolu_002")
	}
	if tc1.Function.Name != "calendar" {
		t.Errorf("tool_calls[1].function.name = %q, want %q", tc1.Function.Name, "calendar")
	}
	var args1 map[string]interface{}
	if err := json.Unmarshal([]byte(tc1.Function.Arguments), &args1); err != nil {
		t.Fatalf("tool_calls[1].function.arguments is not valid JSON: %v", err)
	}
	if d, ok := args1["date"].(string); !ok || d != "2025-01-01" {
		t.Errorf("tool_calls[1] arguments date = %v, want %q", args1["date"], "2025-01-01")
	}

	if choice.FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want %q", choice.FinishReason, "tool_calls")
	}
}

// ====================================================================
// Stream Chunk Translation: Anthropic SSE → OpenAI SSE
// ====================================================================

func TestTranslateStreamChunk_ContentDelta(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	var state StreamState

	chunk := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n"

	translated, err := translator.TranslateStreamChunk([]byte(chunk), "claude-sonnet-4-20250514", &state)
	if err != nil {
		t.Fatalf("TranslateStreamChunk failed: %v", err)
	}

	result := string(translated)
	if !strings.Contains(result, `"content":"Hello"`) {
		t.Errorf("expected OpenAI delta content, got: %s", result)
	}
	if !strings.Contains(result, `"model":"claude-sonnet-4"`) {
		t.Errorf("expected clean model name, got: %s", result)
	}
}

func TestTranslateStreamChunk_MessageStop(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	var state StreamState

	chunk := "data: {\"type\":\"message_stop\"}\n"

	translated, err := translator.TranslateStreamChunk([]byte(chunk), "claude-sonnet-4-20250514", &state)
	if err != nil {
		t.Fatalf("TranslateStreamChunk failed: %v", err)
	}

	if !strings.Contains(string(translated), "data: [DONE]") {
		t.Errorf("expected [DONE], got: %s", translated)
	}
}

func TestTranslateStreamChunk_ConsistentID(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	// Simulate a multi-chunk Anthropic stream split across TCP reads.
	chunks := []string{
		// First TCP read: message_start with Anthropic message ID.
		`event: message_start
data: {"type":"message_start","message":{"id":"msg_abc123","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-20250514","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
		// Second TCP read: content delta.
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`,
		// Third TCP read: another content delta.
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}`,
		// Fourth TCP read: message_delta with usage and stop.
		`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
	}

	var state StreamState
	var allIDs []string

	for _, c := range chunks {
		translated, err := translator.TranslateStreamChunk([]byte(c+"\n"), "claude-sonnet-4-20250514", &state)
		if err != nil {
			t.Fatalf("TranslateStreamChunk failed: %v", err)
		}

		// Extract all "id" fields from the translated SSE data lines.
		for _, line := range strings.Split(string(translated), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				continue
			}
			var obj map[string]interface{}
			if err := json.Unmarshal([]byte(payload), &obj); err != nil {
				t.Fatalf("failed to parse translated chunk: %v", err)
			}
			if id, ok := obj["id"].(string); ok {
				allIDs = append(allIDs, id)
			}
		}
	}

	if len(allIDs) == 0 {
		t.Fatal("expected at least one chunk with an ID")
	}

	// All IDs should be the Anthropic message ID from message_start.
	expectedID := "msg_abc123"
	for i, id := range allIDs {
		if id != expectedID {
			t.Errorf("chunk %d: got id %q, want %q", i, id, expectedID)
		}
	}

	if state.ID != expectedID {
		t.Errorf("state.ID: got %q, want %q", state.ID, expectedID)
	}
}

func TestTranslateStreamChunk_ConsistentID_NoMessageStart(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	// Simulate a stream where message_start has no ID — should fall back to
	// a generated ID and keep it consistent across calls.
	chunks := []string{
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}`,
	}

	var state StreamState
	var allIDs []string

	for _, c := range chunks {
		translated, err := translator.TranslateStreamChunk([]byte(c+"\n"), "claude-sonnet-4-20250514", &state)
		if err != nil {
			t.Fatalf("TranslateStreamChunk failed: %v", err)
		}
		for _, line := range strings.Split(string(translated), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				continue
			}
			var obj map[string]interface{}
			if err := json.Unmarshal([]byte(payload), &obj); err != nil {
				t.Fatalf("failed to parse translated chunk: %v", err)
			}
			if id, ok := obj["id"].(string); ok {
				allIDs = append(allIDs, id)
			}
		}
	}

	if len(allIDs) < 2 {
		t.Fatalf("expected at least 2 IDs, got %d", len(allIDs))
	}

	// All IDs must be identical (generated fallback).
	for i := 1; i < len(allIDs); i++ {
		if allIDs[i] != allIDs[0] {
			t.Errorf("chunk %d id %q != chunk 0 id %q", i, allIDs[i], allIDs[0])
		}
	}

	// Should have the chatcmpl- prefix.
	if !strings.HasPrefix(allIDs[0], "chatcmpl-") {
		t.Errorf("expected chatcmpl- prefix, got %q", allIDs[0])
	}
}

// ====================================================================
// Vertex AI Path Rewriting
// ====================================================================

func TestVertexAIPathRewriter(t *testing.T) {
	rewriter := &VertexAIPathRewriter{
		ProjectID: "my-project",
		Region:    "us-central1",
	}

	tests := []struct {
		name      string
		model     string
		streaming bool
		want      string
	}{
		{
			name:      "standard request",
			model:     "claude-sonnet-4-20250514",
			streaming: false,
			want:      "/v1/projects/my-project/locations/us-central1/publishers/anthropic/models/claude-sonnet-4@20250514:rawPredict",
		},
		{
			name:      "streaming request",
			model:     "claude-sonnet-4-20250514",
			streaming: true,
			want:      "/v1/projects/my-project/locations/us-central1/publishers/anthropic/models/claude-sonnet-4@20250514:streamRawPredict",
		},
		{
			name:      "older model version",
			model:     "claude-3-5-sonnet-20241022",
			streaming: false,
			want:      "/v1/projects/my-project/locations/us-central1/publishers/anthropic/models/claude-3-5-sonnet@20241022:rawPredict",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rewriter.RewritePath(tt.model, tt.streaming)
			if got != tt.want {
				t.Errorf("RewritePath = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestVertexAIPathRewriterWithModelResolver(t *testing.T) {
	rewriter := &VertexAIPathRewriter{
		ProjectID: "my-project",
		Region:    "us-east5", // default region
		ModelResolver: func(model string) (string, string) {
			switch model {
			case "claude-opus-4.7":
				return "claude-opus-4-7", "global"
			case "claude-haiku-4.5":
				return "claude-haiku-4-5", "global"
			case "claude-sonnet-4":
				return "", "global" // no ID override, only region
			default:
				return "", ""
			}
		},
	}

	tests := []struct {
		name      string
		model     string
		streaming bool
		want      string
	}{
		{
			name:  "dots to dashes with region override",
			model: "claude-opus-4.7",
			want:  "/v1/projects/my-project/locations/global/publishers/anthropic/models/claude-opus-4-7:rawPredict",
		},
		{
			name:  "haiku dots to dashes",
			model: "claude-haiku-4.5",
			want:  "/v1/projects/my-project/locations/global/publishers/anthropic/models/claude-haiku-4-5:rawPredict",
		},
		{
			name:  "region override only — no model ID change",
			model: "claude-sonnet-4",
			want:  "/v1/projects/my-project/locations/global/publishers/anthropic/models/claude-sonnet-4:rawPredict",
		},
		{
			name:  "unknown model — uses defaults",
			model: "claude-unknown-99",
			want:  "/v1/projects/my-project/locations/us-east5/publishers/anthropic/models/claude-unknown-99:rawPredict",
		},
		{
			name:      "streaming with resolver",
			model:     "claude-opus-4.7",
			streaming: true,
			want:      "/v1/projects/my-project/locations/global/publishers/anthropic/models/claude-opus-4-7:streamRawPredict",
		},
		{
			name:  "date-suffixed model resolves via Display name",
			model: "claude-opus-4.7-20250514",
			want:  "/v1/projects/my-project/locations/global/publishers/anthropic/models/claude-opus-4-7@20250514:rawPredict",
		},
		{
			name:  "date-suffixed sonnet — region only, suffix preserved",
			model: "claude-sonnet-4-20250514",
			want:  "/v1/projects/my-project/locations/global/publishers/anthropic/models/claude-sonnet-4@20250514:rawPredict",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rewriter.RewritePath(tt.model, tt.streaming)
			if got != tt.want {
				t.Errorf("RewritePath = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestVertexAIPathRewriterNilResolver(t *testing.T) {
	// Without a resolver, behavior is unchanged from the original.
	rewriter := &VertexAIPathRewriter{
		ProjectID: "my-project",
		Region:    "global",
	}
	got := rewriter.RewritePath("claude-opus-4.7", false)
	want := "/v1/projects/my-project/locations/global/publishers/anthropic/models/claude-opus-4.7:rawPredict"
	if got != want {
		t.Errorf("RewritePath = %q, want %q", got, want)
	}
}

func TestVertexAIUpstreamURL(t *testing.T) {
	tests := []struct {
		region string
		want   string
	}{
		{"global", "https://aiplatform.googleapis.com"},
		{"us", "https://aiplatform.us.rep.googleapis.com"},
		{"eu", "https://aiplatform.eu.rep.googleapis.com"},
		{"us-central1", "https://us-central1-aiplatform.googleapis.com"},
		{"europe-west4", "https://europe-west4-aiplatform.googleapis.com"},
	}
	for _, tt := range tests {
		t.Run(tt.region, func(t *testing.T) {
			got := VertexAIUpstreamURL(tt.region)
			if got != tt.want {
				t.Errorf("VertexAIUpstreamURL(%q) = %q, want %q", tt.region, got, tt.want)
			}
		})
	}
}

// ====================================================================
// MaaS Path Rewriters
// ====================================================================

func TestVertexAIMaaSPathRewriter(t *testing.T) {
	rewriter := &VertexAIMaaSPathRewriter{
		ProjectID: "my-project",
		Region:    "us-central1",
		Publisher: "mistralai",
	}

	tests := []struct {
		name      string
		model     string
		streaming bool
		want      string
	}{
		{
			name:      "non-streaming Mistral",
			model:     "mistral-medium-3",
			streaming: false,
			want:      "/v1/projects/my-project/locations/us-central1/publishers/mistralai/models/mistral-medium-3:rawPredict",
		},
		{
			name:      "streaming Mistral",
			model:     "mistral-medium-3",
			streaming: true,
			want:      "/v1/projects/my-project/locations/us-central1/publishers/mistralai/models/mistral-medium-3:streamRawPredict",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rewriter.RewritePath(tt.model, tt.streaming)
			if got != tt.want {
				t.Errorf("RewritePath = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestVertexAIGeminiOAIPathRewriter_DeepSeek(t *testing.T) {
	rewriter := &VertexAIGeminiOAIPathRewriter{
		ProjectID: "my-project",
		Region:    "global",
	}

	wantPath := "/v1/projects/my-project/locations/global/endpoints/openapi/chat/completions"

	// Non-streaming
	got := rewriter.RewritePath("deepseek-v3.2-maas", false)
	if got != wantPath {
		t.Errorf("non-streaming DeepSeek RewritePath = %q, want %q", got, wantPath)
	}

	// Streaming — same path for OpenAI-compat (model is in body, not URL)
	got = rewriter.RewritePath("deepseek-v3.2-maas", true)
	if got != wantPath {
		t.Errorf("streaming DeepSeek RewritePath = %q, want %q", got, wantPath)
	}
}

// ====================================================================
// Issue 2: Empty model guard
// ====================================================================

func TestVertexAIMaaSPathRewriter_EmptyModel(t *testing.T) {
	rewriter := &VertexAIMaaSPathRewriter{
		ProjectID: "my-project",
		Region:    "us-central1",
		Publisher: "mistralai",
	}

	// Empty model should return empty string, not a malformed URL.
	got := rewriter.RewritePath("", false)
	if got != "" {
		t.Errorf("RewritePath(\"\", false) = %q, want empty string", got)
	}

	got = rewriter.RewritePath("", true)
	if got != "" {
		t.Errorf("RewritePath(\"\", true) = %q, want empty string", got)
	}
}

func TestTranslateResponse_CacheTokens(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	tests := []struct {
		name           string
		usage          string
		wantPrompt     int64
		wantCompletion int64
		wantTotal      int64
		wantCached     *int64
	}{
		{
			name:           "no cache",
			usage:          `{"input_tokens":10,"output_tokens":8}`,
			wantPrompt:     10,
			wantCompletion: 8,
			wantTotal:      18,
		},
		{
			name:           "cache read only",
			usage:          `{"input_tokens":4,"cache_read_input_tokens":1600,"output_tokens":6}`,
			wantPrompt:     1604,
			wantCompletion: 6,
			wantTotal:      1610,
			wantCached:     int64Ptr(1600),
		},
		{
			name:           "read and creation",
			usage:          `{"input_tokens":21,"cache_read_input_tokens":188086,"cache_creation_input_tokens":500,"output_tokens":42}`,
			wantPrompt:     188607,
			wantCompletion: 42,
			wantTotal:      188649,
			wantCached:     int64Ptr(188086),
		},
		{
			name:           "creation only",
			usage:          `{"input_tokens":5,"cache_creation_input_tokens":2000,"output_tokens":3}`,
			wantPrompt:     2005,
			wantCompletion: 3,
			wantTotal:      2008,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":` + tt.usage + `}`
			translated, err := translator.TranslateResponse([]byte(body), "claude-sonnet-4-20250514")
			if err != nil {
				t.Fatalf("TranslateResponse failed: %v", err)
			}
			var result openAIResponse
			if err := json.Unmarshal(translated, &result); err != nil {
				t.Fatalf("failed to unmarshal: %v", err)
			}
			assertUsage(t, &result.Usage, tt.wantPrompt, tt.wantCompletion, tt.wantTotal, tt.wantCached)
		})
	}
}

func TestTranslateStreamChunk_Usage(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	start := func(usage string) string {
		if usage == "" {
			return `{"type":"message_start","message":{"id":"msg_1","role":"assistant","content":[]}}`
		}
		return `{"type":"message_start","message":{"id":"msg_1","role":"assistant","content":[],"usage":` + usage + `}}`
	}
	delta := func(usage string) string {
		if usage == "" {
			return `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`
		}
		return `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + usage + `}`
	}

	tests := []struct {
		name           string
		events         []string
		wantUsage      bool
		wantPrompt     int64
		wantCompletion int64
		wantTotal      int64
		wantCached     *int64
	}{
		{
			name: "start carries cache, delta only output",
			events: []string{
				start(`{"input_tokens":21,"cache_read_input_tokens":50000,"cache_creation_input_tokens":200,"output_tokens":1}`),
				delta(`{"output_tokens":42}`),
			},
			wantUsage:      true,
			wantPrompt:     50221,
			wantCompletion: 42,
			wantTotal:      50263,
			wantCached:     int64Ptr(50000),
		},
		{
			name: "delta repeats everything",
			events: []string{
				start(`{"input_tokens":10,"cache_read_input_tokens":5000,"cache_creation_input_tokens":50}`),
				delta(`{"input_tokens":10,"output_tokens":42,"cache_read_input_tokens":5000,"cache_creation_input_tokens":50}`),
			},
			wantUsage:      true,
			wantPrompt:     5060,
			wantCompletion: 42,
			wantTotal:      5102,
			wantCached:     int64Ptr(5000),
		},
		{
			name: "delta has final cache values",
			events: []string{
				start(`{"input_tokens":21,"cache_read_input_tokens":50000,"cache_creation_input_tokens":200}`),
				delta(`{"output_tokens":42,"cache_read_input_tokens":188086,"cache_creation_input_tokens":500}`),
			},
			wantUsage:      true,
			wantPrompt:     188607,
			wantCompletion: 42,
			wantTotal:      188649,
			wantCached:     int64Ptr(188086),
		},
		{
			name: "no message_start usage",
			events: []string{
				start(""),
				delta(`{"output_tokens":5}`),
			},
			wantUsage:      true,
			wantPrompt:     0,
			wantCompletion: 5,
			wantTotal:      5,
		},
		{
			name: "no usage anywhere",
			events: []string{
				start(""),
				delta(""),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var state StreamState
			var payloads []map[string]json.RawMessage
			for _, ev := range tt.events {
				out, err := translator.TranslateStreamChunk([]byte("data: "+ev+"\n\n"), "claude-sonnet-4-20250514", &state)
				if err != nil {
					t.Fatalf("TranslateStreamChunk failed: %v", err)
				}
				payloads = append(payloads, parseSSEPayloads(t, out)...)
			}

			var withUsage []map[string]json.RawMessage
			for _, p := range payloads {
				if _, ok := p["usage"]; ok {
					withUsage = append(withUsage, p)
				}
			}

			if !tt.wantUsage {
				if len(withUsage) != 0 {
					t.Fatalf("expected no usage, got %d chunks with usage", len(withUsage))
				}
				return
			}
			if len(withUsage) != 1 {
				t.Fatalf("chunks with usage = %d, want 1", len(withUsage))
			}

			var chunk openAIStreamChunk
			raw, _ := json.Marshal(withUsage[0])
			if err := json.Unmarshal(raw, &chunk); err != nil {
				t.Fatalf("failed to unmarshal usage chunk: %v", err)
			}
			if len(chunk.Choices) != 1 || chunk.Choices[0].FinishReason == "" {
				t.Errorf("usage chunk should carry finish_reason, got %+v", chunk.Choices)
			}
			assertUsage(t, chunk.Usage, tt.wantPrompt, tt.wantCompletion, tt.wantTotal, tt.wantCached)
		})
	}
}

func TestTranslateStreamChunk_SplitLines(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	const model = "claude-sonnet-4-20250514"

	stream := "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_split","role":"assistant","content":[],"usage":{"input_tokens":21,"cache_read_input_tokens":188086,"cache_creation_input_tokens":500,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"

	type summary struct {
		content string
		finish  string
		usage   openAIUsage
		done    int
	}
	summarize := func(t *testing.T, out []byte) summary {
		t.Helper()
		var s summary
		for _, line := range strings.Split(string(out), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				s.done++
				continue
			}
			var chunk openAIStreamChunk
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				t.Fatalf("invalid translated chunk %q: %v", payload, err)
			}
			for _, c := range chunk.Choices {
				s.content += c.Delta.Content
				if c.FinishReason != "" {
					s.finish = c.FinishReason
				}
			}
			if chunk.Usage != nil {
				s.usage = *chunk.Usage
			}
		}
		return s
	}
	feed := func(t *testing.T, parts ...[]byte) summary {
		t.Helper()
		var state StreamState
		var out []byte
		for _, p := range parts {
			b, err := translator.TranslateStreamChunk(p, model, &state)
			if err != nil {
				t.Fatalf("TranslateStreamChunk failed: %v", err)
			}
			out = append(out, b...)
		}
		if len(state.partial) != 0 {
			t.Errorf("partial not drained: %q", state.partial)
		}
		return summarize(t, out)
	}
	equal := func(a, b summary) bool {
		if a.content != b.content || a.finish != b.finish || a.done != b.done {
			return false
		}
		if a.usage.PromptTokens != b.usage.PromptTokens ||
			a.usage.CompletionTokens != b.usage.CompletionTokens ||
			a.usage.TotalTokens != b.usage.TotalTokens {
			return false
		}
		if (a.usage.PromptTokensDetails == nil) != (b.usage.PromptTokensDetails == nil) {
			return false
		}
		return a.usage.PromptTokensDetails == nil ||
			a.usage.PromptTokensDetails.CachedTokens == b.usage.PromptTokensDetails.CachedTokens
	}

	data := []byte(stream)
	want := feed(t, data)
	if want.content != "Hello world" || want.finish != "stop" || want.done != 1 ||
		want.usage.PromptTokens != 188607 || want.usage.PromptTokensDetails == nil ||
		want.usage.PromptTokensDetails.CachedTokens != 188086 {
		t.Fatalf("unexpected baseline: %+v", want)
	}

	for i := 0; i <= len(data); i++ {
		if got := feed(t, data[:i], data[i:]); !equal(got, want) {
			t.Fatalf("split at %d: got %+v, want %+v", i, got, want)
		}
	}

	// The proxy reuses one read buffer, so bytes kept from an earlier read
	// must survive that buffer being overwritten by the next read.
	for _, size := range []int{1, 7, 64, 4096} {
		var state StreamState
		var out []byte
		readBuf := make([]byte, size)
		for off := 0; off < len(data); off += size {
			n := copy(readBuf, data[off:])
			b, err := translator.TranslateStreamChunk(readBuf[:n], model, &state)
			if err != nil {
				t.Fatalf("TranslateStreamChunk failed: %v", err)
			}
			out = append(out, b...)
			for i := range readBuf {
				readBuf[i] = 'X'
			}
		}
		if got := summarize(t, out); !equal(got, want) {
			t.Fatalf("reused %d-byte buffer: got %+v, want %+v", size, got, want)
		}
	}

	bytesParts := make([][]byte, len(data))
	for i := range data {
		bytesParts[i] = []byte{data[i]}
	}
	if got := feed(t, bytesParts...); !equal(got, want) {
		t.Fatalf("1-byte chunks: got %+v, want %+v", got, want)
	}
}

func TestTranslateStreamChunk_OversizedLineDropped(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	const model = "claude-sonnet-4-20250514"

	// The tail of the oversized line looks like a valid event; it must not be
	// emitted however the reads are split.
	oversized := append(bytes.Repeat([]byte("x"), maxStreamPartialLine+10),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"LEAK"}}`)...)
	next := `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}` + "\n" +
		`data: {"type":"message_stop"}` + "\n"
	stream := append(append(oversized, '\n'), next...)
	nlAt := len(oversized)

	schedules := map[string][]int{
		"single read":                   nil,
		"split right before newline":    {nlAt},
		"split right after newline":     {nlAt + 1},
		"split inside the long line":    {maxStreamPartialLine / 2},
		"cap exceeded before newline":   {maxStreamPartialLine + 5, nlAt},
		"newline shares read with tail": {maxStreamPartialLine + 5},
		"split inside the next line":    {nlAt + 10},
	}

	for name, cuts := range schedules {
		t.Run(name, func(t *testing.T) {
			var state StreamState
			var out []byte
			prev := 0
			for _, c := range append(cuts, len(stream)) {
				b, err := translator.TranslateStreamChunk(stream[prev:c], model, &state)
				if err != nil {
					t.Fatalf("TranslateStreamChunk failed: %v", err)
				}
				out = append(out, b...)
				prev = c
			}
			got := string(out)
			if strings.Contains(got, "LEAK") {
				t.Errorf("oversized line content leaked into output")
			}
			if !strings.Contains(got, `"content":"ok"`) || !strings.Contains(got, "data: [DONE]") {
				t.Errorf("expected events after the oversized line, got %q", got)
			}
			if len(state.partial) != 0 || state.discarding {
				t.Errorf("state not reset: partial=%d discarding=%v", len(state.partial), state.discarding)
			}
		})
	}
}

func TestTranslateStreamChunk_MultipleMessageDeltas(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	tests := []struct {
		name       string
		events     []string
		wantFinish string
		wantOutput int64
	}{
		{
			name: "intermediate delta without stop_reason",
			events: []string{
				`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":10}}}`,
				`{"type":"message_delta","delta":{},"usage":{"output_tokens":3}}`,
				`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":9}}`,
				`{"type":"message_stop"}`,
			},
			wantFinish: "length",
			wantOutput: 9,
		},
		{
			name: "no stop_reason at all finishes at message_stop",
			events: []string{
				`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":10}}}`,
				`{"type":"message_delta","delta":{},"usage":{"output_tokens":4}}`,
				`{"type":"message_stop"}`,
			},
			wantFinish: "stop",
			wantOutput: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var state StreamState
			var out []byte
			for _, ev := range tt.events {
				b, err := translator.TranslateStreamChunk([]byte("data: "+ev+"\n\n"), "claude-sonnet-4-20250514", &state)
				if err != nil {
					t.Fatalf("TranslateStreamChunk failed: %v", err)
				}
				out = append(out, b...)
			}

			var finishes []openAIStreamChunk
			for _, p := range parseSSEPayloads(t, out) {
				raw, _ := json.Marshal(p)
				var chunk openAIStreamChunk
				if err := json.Unmarshal(raw, &chunk); err != nil {
					t.Fatalf("failed to unmarshal chunk: %v", err)
				}
				if len(chunk.Choices) > 0 && chunk.Choices[0].FinishReason != "" {
					finishes = append(finishes, chunk)
				}
			}
			if len(finishes) != 1 {
				t.Fatalf("finishing chunks = %d, want 1", len(finishes))
			}
			if got := finishes[0].Choices[0].FinishReason; got != tt.wantFinish {
				t.Errorf("finish_reason = %q, want %q", got, tt.wantFinish)
			}
			assertUsage(t, finishes[0].Usage, 10, tt.wantOutput, 10+tt.wantOutput, nil)
			if !strings.HasSuffix(string(out), "data: [DONE]\n\n") {
				t.Errorf("stream should end with [DONE], got %q", out)
			}
		})
	}
}

func TestAnthropicUsageToOpenAI_ClampsNegative(t *testing.T) {
	u := anthropicUsage{InputTokens: 10, OutputTokens: 5, CacheReadInputTokens: -100, CacheCreationInputTokens: -7}
	assertUsage(t, u.toOpenAI(), 10, 5, 15, nil)
}

func int64Ptr(v int64) *int64 { return &v }

func parseSSEPayloads(t *testing.T, out []byte) []map[string]json.RawMessage {
	t.Helper()
	var payloads []map[string]json.RawMessage
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			t.Fatalf("failed to parse translated chunk %q: %v", payload, err)
		}
		payloads = append(payloads, obj)
	}
	return payloads
}

func assertUsage(t *testing.T, got *openAIUsage, prompt, completion, total int64, cached *int64) {
	t.Helper()
	if got == nil {
		t.Fatal("usage is nil")
	}
	if got.PromptTokens != prompt {
		t.Errorf("prompt_tokens = %d, want %d", got.PromptTokens, prompt)
	}
	if got.CompletionTokens != completion {
		t.Errorf("completion_tokens = %d, want %d", got.CompletionTokens, completion)
	}
	if got.TotalTokens != total {
		t.Errorf("total_tokens = %d, want %d", got.TotalTokens, total)
	}
	switch {
	case cached == nil && got.PromptTokensDetails != nil:
		t.Errorf("prompt_tokens_details = %+v, want nil", got.PromptTokensDetails)
	case cached != nil && got.PromptTokensDetails == nil:
		t.Errorf("prompt_tokens_details = nil, want cached_tokens %d", *cached)
	case cached != nil && got.PromptTokensDetails.CachedTokens != *cached:
		t.Errorf("cached_tokens = %d, want %d", got.PromptTokensDetails.CachedTokens, *cached)
	}
}

// ====================================================================
// ResponseFormat → OutputConfig Translation Tests
// ====================================================================

func TestTranslateRequest_ResponseFormatJSONSchema(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	reqBody := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [{"role": "user", "content": "Review this PR"}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {
				"name": "review_result",
				"strict": true,
				"schema": {
					"$schema": "https://json-schema.org/draft/2020-12/schema",
					"$id": "https://example.com/review.schema.json",
					"type": "object",
					"properties": {
						"summary": {"type": "string"},
						"nested": {
							"type": "object",
							"properties": {
								"score": {"type": "integer"}
							}
						},
						"findings": {
							"type": "array",
							"items": {
								"type": "object",
								"additionalProperties": false,
								"properties": {
									"message": {"type": "string"}
								}
							}
						},
						"nullable_obj": {
							"type": ["object", "null"],
							"properties": {
								"k": {"type": "string"}
							}
						},
						"choice": {
							"anyOf": [
								{
									"type": "object",
									"properties": {"ok": {"type": "boolean"}}
								},
								{"type": "null"}
							]
						}
					},
					"$defs": {
						"Meta": {
							"properties": {"source": {"type": "string"}}
						}
					}
				}
			}
		}
	}`

	out, _, err := translator.TranslateRequest([]byte(reqBody))
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}

	if _, hasRF := parsed["response_format"]; hasRF {
		t.Error("Anthropic request must not contain response_format")
	}

	oc, ok := parsed["output_config"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected output_config map, got %T (%v)", parsed["output_config"], parsed["output_config"])
	}
	format, ok := oc["format"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected output_config.format map, got %T", oc["format"])
	}
	if format["type"] != "json_schema" {
		t.Errorf("format.type = %v, want json_schema", format["type"])
	}

	schema, ok := format["schema"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected schema map, got %T", format["schema"])
	}
	if _, exists := schema["$schema"]; exists {
		t.Error("$schema should be stripped")
	}
	if _, exists := schema["$id"]; exists {
		t.Error("$id should be stripped")
	}
	if ap, exists := schema["additionalProperties"]; !exists || ap != false {
		t.Errorf("root additionalProperties = %v, want false", ap)
	}

	props := schema["properties"].(map[string]interface{})
	nested := props["nested"].(map[string]interface{})
	if ap, exists := nested["additionalProperties"]; !exists || ap != false {
		t.Errorf("nested additionalProperties = %v, want false", ap)
	}

	findings := props["findings"].(map[string]interface{})
	items := findings["items"].(map[string]interface{})
	if ap, exists := items["additionalProperties"]; !exists || ap != false {
		t.Errorf("explicit items.additionalProperties = %v, want false", ap)
	}

	nullableObj := props["nullable_obj"].(map[string]interface{})
	if ap, exists := nullableObj["additionalProperties"]; !exists || ap != false {
		t.Errorf("nullable_obj additionalProperties = %v, want false", ap)
	}

	choice := props["choice"].(map[string]interface{})
	anyOf := choice["anyOf"].([]interface{})
	branch0 := anyOf[0].(map[string]interface{})
	if ap, exists := branch0["additionalProperties"]; !exists || ap != false {
		t.Errorf("anyOf branch0 additionalProperties = %v, want false", ap)
	}

	defs := schema["$defs"].(map[string]interface{})
	meta := defs["Meta"].(map[string]interface{})
	if ap, exists := meta["additionalProperties"]; !exists || ap != false {
		t.Errorf("$defs.Meta additionalProperties = %v, want false", ap)
	}
}

func TestTranslateRequest_ResponseFormatIgnoredForTextAndJSONObject(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	for _, rfType := range []string{"text", "json_object"} {
		reqBody := `{"model":"claude-sonnet-4-20250514","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"` + rfType + `"}}`
		out, _, err := translator.TranslateRequest([]byte(reqBody))
		if err != nil {
			t.Fatalf("TranslateRequest(%s): %v", rfType, err)
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, exists := parsed["output_config"]; exists {
			t.Errorf("%s response_format should not set output_config", rfType)
		}
	}
}

func TestTranslateRequest_ResponseFormatWithToolsAndCacheControl(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	reqBody := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [
			{"role": "system", "content": "You are a reviewer."},
			{"role": "user", "content": "Inspect"}
		],
		"tools": [{
			"type": "function",
			"function": {
				"name": "get_file",
				"description": "Read a file",
				"parameters": {"type": "object", "properties": {"path": {"type": "string"}}}
			}
		}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {
				"name": "out",
				"schema": {"type": "object", "properties": {"ok": {"type": "boolean"}}}
			}
		}
	}`

	out, _, err := translator.TranslateRequestWithModeAndTTL([]byte(reqBody), CachingAuto, CacheTTL5m)
	if err != nil {
		t.Fatalf("TranslateRequestWithModeAndTTL: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if _, ok := parsed["tools"].([]interface{}); !ok {
		t.Error("expected tools in Anthropic request")
	}
	if _, ok := parsed["output_config"].(map[string]interface{}); !ok {
		t.Error("expected output_config in Anthropic request")
	}
	sysBlocks, ok := parsed["system"].([]interface{})
	if !ok || len(sysBlocks) == 0 {
		t.Fatalf("expected system content blocks with cache_control, got %T", parsed["system"])
	}
	blk := sysBlocks[0].(map[string]interface{})
	if _, ok := blk["cache_control"].(map[string]interface{}); !ok {
		t.Error("expected cache_control on system block")
	}
}

func TestNormalizeAnthropicJSONSchema_DoesNotMutateInput(t *testing.T) {
	input := map[string]interface{}{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type":    "object",
		"properties": map[string]interface{}{
			"child": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"x": map[string]interface{}{"type": "string"},
				},
			},
		},
	}

	got, err := normalizeAnthropicJSONSchema(input)
	if err != nil {
		t.Fatalf("normalizeAnthropicJSONSchema: %v", err)
	}

	if _, exists := input["$schema"]; !exists {
		t.Error("input map mutated: $schema removed")
	}
	if _, exists := input["additionalProperties"]; exists {
		t.Error("input map mutated: additionalProperties added")
	}
	childIn := input["properties"].(map[string]interface{})["child"].(map[string]interface{})
	if _, exists := childIn["additionalProperties"]; exists {
		t.Error("nested input map mutated: additionalProperties added")
	}

	if got["additionalProperties"] != false {
		t.Errorf("got.additionalProperties = %v, want false", got["additionalProperties"])
	}
}

func TestTranslateRequest_ResponseFormatRejectsOpenAdditionalProperties(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	cases := []struct {
		name   string
		schema string
	}{
		{
			name:   "additionalProperties true",
			schema: `{"type":"object","additionalProperties":true,"properties":{"x":{"type":"string"}}}`,
		},
		{
			name:   "additionalProperties subschema",
			schema: `{"type":"object","additionalProperties":{"type":"string"},"properties":{"x":{"type":"string"}}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqBody := `{"model":"claude-sonnet-4-20250514","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema","json_schema":{"name":"open","schema":` + tc.schema + `}}}`
			_, _, err := translator.TranslateRequest([]byte(reqBody))
			if err == nil {
				t.Fatal("expected error for unsupported additionalProperties, got nil")
			}
			if !strings.Contains(err.Error(), "additionalProperties: false") {
				t.Errorf("error = %q, want mention of additionalProperties: false", err.Error())
			}
		})
	}
}

func TestTranslateRequest_ResponseFormatFlattensObjectAllOf(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	reqBody := `{
		"model": "claude-sonnet-4-20250514",
		"messages": [{"role": "user", "content": "hi"}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {
				"name": "composed",
				"schema": {
					"type": "object",
					"allOf": [
						{"type": "object", "properties": {"a": {"type": "string"}}, "required": ["a"]},
						{"type": "object", "properties": {"b": {"type": "integer"}}, "required": ["b"]}
					]
				}
			}
		}
	}`

	out, _, err := translator.TranslateRequest([]byte(reqBody))
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	schema := parsed["output_config"].(map[string]interface{})["format"].(map[string]interface{})["schema"].(map[string]interface{})
	if _, exists := schema["allOf"]; exists {
		t.Error("expected allOf to be flattened and removed")
	}
	if ap, exists := schema["additionalProperties"]; !exists || ap != false {
		t.Errorf("additionalProperties = %v, want false", ap)
	}

	props := schema["properties"].(map[string]interface{})
	if _, hasA := props["a"]; !hasA {
		t.Error("expected flattened property a")
	}
	if _, hasB := props["b"]; !hasB {
		t.Error("expected flattened property b")
	}

	reqSlice := schema["required"].([]interface{})
	if len(reqSlice) != 2 || reqSlice[0] != "a" || reqSlice[1] != "b" {
		t.Errorf("required = %v, want [a b]", reqSlice)
	}
}

func TestTranslateRequest_ResponseFormatRejectsUnsafeComposition(t *testing.T) {
	translator := &AnthropicFormatTranslator{}
	cases := []struct {
		name   string
		schema string
	}{
		{
			name:   "allOf with $ref",
			schema: `{"type":"object","allOf":[{"$ref":"#/$defs/Base"}],"$defs":{"Base":{"type":"object","properties":{"a":{"type":"string"}}}}}`,
		},
		{
			name:   "allOf conflicting property keys",
			schema: `{"type":"object","allOf":[{"type":"object","properties":{"a":{"type":"string"}}},{"type":"object","properties":{"a":{"type":"integer"}}}]}`,
		},
		{
			name:   "object root with inline oneOf",
			schema: `{"type":"object","oneOf":[{"properties":{"a":{"type":"string"}}},{"properties":{"b":{"type":"string"}}}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqBody := `{"model":"claude-sonnet-4-20250514","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema","json_schema":{"name":"unsafe","schema":` + tc.schema + `}}}`
			_, _, err := translator.TranslateRequest([]byte(reqBody))
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestTranslateRequest_ResponseFormatHardening(t *testing.T) {
	translator := &AnthropicFormatTranslator{}

	t.Run("rejects nested $id when $ref is present", func(t *testing.T) {
		reqBody := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "nested_id",
					"schema": {
						"type": "object",
						"$defs": {"Value": {"type": "string"}},
						"properties": {
							"inner": {
								"$id": "https://example.com/inner",
								"$defs": {"Value": {"type": "integer"}},
								"$ref": "#/$defs/Value"
							}
						}
					}
				}
			}
		}`
		if _, _, err := translator.TranslateRequest([]byte(reqBody)); err == nil {
			t.Fatal("expected error when removing nested $id alongside $ref")
		}
	})

	t.Run("allows root $id with $ref and nested $id without $ref", func(t *testing.T) {
		reqBody := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "nested_id_no_ref",
					"schema": {
						"$id": "https://example.com/root",
						"type": "object",
						"properties": {
							"inner": {
								"$id": "https://example.com/inner",
								"type": "string"
							}
						}
					}
				}
			}
		}`
		if _, _, err := translator.TranslateRequest([]byte(reqBody)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects allOf branch with unsupported assertion keyword maxProperties", func(t *testing.T) {
		reqBody := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "max_props",
					"schema": {
						"type": "object",
						"allOf": [
							{"type": "object", "properties": {"a": {"type": "string"}, "b": {"type": "string"}}, "maxProperties": 1}
						]
					}
				}
			}
		}`
		if _, _, err := translator.TranslateRequest([]byte(reqBody)); err == nil {
			t.Fatal("expected error for unsupported maxProperties in allOf branch")
		}
	})

	t.Run("narrows nullable object parent type when allOf branch requires object", func(t *testing.T) {
		reqBody := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "narrow_type",
					"schema": {
						"type": ["object", "null"],
						"allOf": [
							{"type": "object", "properties": {"a": {"type": "string"}}}
						]
					}
				}
			}
		}`
		out, _, err := translator.TranslateRequest([]byte(reqBody))
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		schema := parsed["output_config"].(map[string]interface{})["format"].(map[string]interface{})["schema"].(map[string]interface{})
		if schema["type"] != "object" {
			t.Errorf("schema type = %v, want narrowed \"object\"", schema["type"])
		}
	})

	t.Run("rejects closed allOf branch flattened with extra properties", func(t *testing.T) {
		reqBody := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "closed_branch",
					"schema": {
						"type": "object",
						"properties": {"b": {"type": "string"}},
						"allOf": [
							{"type": "object", "properties": {"a": {"type": "string"}}, "required": ["a"], "additionalProperties": false}
						]
					}
				}
			}
		}`
		if _, _, err := translator.TranslateRequest([]byte(reqBody)); err == nil {
			t.Fatal("expected error for closed allOf branch flattening with parent property b")
		}
	})

	t.Run("rejects json_schema response_format without schema", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rf   string
		}{
			{"missing schema", `{"type":"json_schema","json_schema":{"name":"empty"}}`},
			{"null schema", `{"type":"json_schema","json_schema":{"name":"empty","schema":null}}`},
			{"missing json_schema", `{"type":"json_schema"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reqBody := `{"model":"claude-sonnet-4-20250514","messages":[{"role":"user","content":"hi"}],"response_format":` + tc.rf + `}`
				if _, _, err := translator.TranslateRequest([]byte(reqBody)); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}
	})

	t.Run("serializes explicit empty schema map", func(t *testing.T) {
		reqBody := `{"model":"claude-sonnet-4-20250514","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema","json_schema":{"name":"any_obj","schema":{}}}}`
		out, _, err := translator.TranslateRequest([]byte(reqBody))
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		if !strings.Contains(string(out), `"schema":{}`) {
			t.Errorf("expected explicit empty schema to serialize as \"schema\":{}, got: %s", out)
		}
	})

	t.Run("allows property named $ref alongside sibling schema with unused $id", func(t *testing.T) {
		reqBody := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "prop_named_ref",
					"schema": {
						"type": "object",
						"properties": {
							"$ref": {"type": "string"},
							"label": {"$id": "https://example.com/label", "type": "string"}
						}
					}
				}
			}
		}`
		if _, _, err := translator.TranslateRequest([]byte(reqBody)); err != nil {
			t.Fatalf("unexpected error when property is named $ref: %v", err)
		}
	})

	t.Run("rewrites root $id self-references and rejects non-local $ref", func(t *testing.T) {
		reqBody := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "root_id_self_ref",
					"schema": {
						"$id": "https://example.com/root",
						"type": "object",
						"$defs": {"Value": {"type": "string"}},
						"properties": {
							"v": {"$ref": "https://example.com/root#/$defs/Value"}
						}
					}
				}
			}
		}`
		out, _, err := translator.TranslateRequest([]byte(reqBody))
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		schema := parsed["output_config"].(map[string]interface{})["format"].(map[string]interface{})["schema"].(map[string]interface{})
		if _, hasID := schema["$id"]; hasID {
			t.Error("expected root $id to be stripped")
		}
		vProp := schema["properties"].(map[string]interface{})["v"].(map[string]interface{})
		if vProp["$ref"] != "#/$defs/Value" {
			t.Errorf("rewritten $ref = %v, want #/$defs/Value", vProp["$ref"])
		}

		badReq := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "external_ref",
					"schema": {
						"$id": "https://example.com/root",
						"type": "object",
						"properties": {
							"v": {"$ref": "https://other.example.com/common.json#/$defs/Value"}
						}
					}
				}
			}
		}`
		if _, _, err := translator.TranslateRequest([]byte(badReq)); err == nil {
			t.Fatal("expected error for non-local $ref when stripping root $id")
		}
	})

	t.Run("flattens allOf object composition omitting parent type and properties", func(t *testing.T) {
		reqBody := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "typeless_allof",
					"schema": {
						"allOf": [
							{"properties": {"a": {"type": "string"}}, "required": ["a"]},
							{"properties": {"b": {"type": "integer"}}, "required": ["b"]}
						]
					}
				}
			}
		}`
		out, _, err := translator.TranslateRequest([]byte(reqBody))
		if err != nil {
			t.Fatalf("TranslateRequest: %v", err)
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		schema := parsed["output_config"].(map[string]interface{})["format"].(map[string]interface{})["schema"].(map[string]interface{})
		if _, hasAllOf := schema["allOf"]; hasAllOf {
			t.Error("expected typeless allOf object composition to be flattened")
		}
		if schema["additionalProperties"] != false {
			t.Errorf("additionalProperties = %v, want false", schema["additionalProperties"])
		}
		props := schema["properties"].(map[string]interface{})
		if _, hasA := props["a"]; !hasA {
			t.Error("missing property a")
		}
		if _, hasB := props["b"]; !hasB {
			t.Error("missing property b")
		}
	})

	t.Run("rejects $ref targeting inside flattened allOf", func(t *testing.T) {
		reqBody := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "ref_into_allof",
					"schema": {
						"type": "object",
						"properties": {
							"b": {"$ref": "#/allOf/0/properties/a"}
						},
						"allOf": [
							{"properties": {"a": {"type": "string"}}}
						]
					}
				}
			}
		}`
		if _, _, err := translator.TranslateRequest([]byte(reqBody)); err == nil {
			t.Fatal("expected error for $ref pointing into flattened allOf")
		}
	})

	t.Run("rejects object schema with sibling $ref while keeping pure $ref working", func(t *testing.T) {
		badReq := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "sibling_ref",
					"schema": {
						"type": "object",
						"$ref": "#/$defs/Record",
						"$defs": {
							"Record": {
								"type": "object",
								"properties": {"id": {"type": "string"}},
								"required": ["id"],
								"additionalProperties": false
							}
						}
					}
				}
			}
		}`
		if _, _, err := translator.TranslateRequest([]byte(badReq)); err == nil {
			t.Fatal("expected error for object schema with sibling $ref")
		}

		goodReq := `{
			"model": "claude-sonnet-4-20250514",
			"messages": [{"role": "user", "content": "hi"}],
			"response_format": {
				"type": "json_schema",
				"json_schema": {
					"name": "pure_ref",
					"schema": {
						"type": "object",
						"properties": {
							"record": {"$ref": "#/$defs/Record"}
						},
						"required": ["record"],
						"$defs": {
							"Record": {
								"type": "object",
								"properties": {"id": {"type": "string"}},
								"required": ["id"]
							}
						}
					}
				}
			}
		}`
		if _, _, err := translator.TranslateRequest([]byte(goodReq)); err != nil {
			t.Fatalf("unexpected error for pure $ref property: %v", err)
		}
	})
}
