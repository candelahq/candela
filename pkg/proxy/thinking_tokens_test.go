package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/candelahq/candela/pkg/costcalc"
)

func TestExtractThinkingTokens_Standard(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		body     string
		want     int64
	}{
		{
			name:     "google thoughtsTokenCount",
			provider: "google",
			body:     `{"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":50,"thoughtsTokenCount":300,"totalTokenCount":1350}}`,
			want:     300,
		},
		{
			name:     "gemini-vertex absent thoughts",
			provider: "gemini-vertex",
			body:     `{"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":50,"totalTokenCount":1050}}`,
			want:     0,
		},
		{
			name:     "openai reasoning_tokens",
			provider: "openai",
			body:     `{"usage":{"prompt_tokens":1000,"completion_tokens":350,"total_tokens":1350,"completion_tokens_details":{"reasoning_tokens":300}}}`,
			want:     300,
		},
		{
			name:     "gemini-oai absent details",
			provider: "gemini-oai",
			body:     `{"usage":{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050}}`,
			want:     0,
		},
		{
			name:     "negative clamped",
			provider: "openai",
			body:     `{"usage":{"completion_tokens_details":{"reasoning_tokens":-10}}}`,
			want:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractThinkingTokens(tt.provider, []byte(tt.body)); got != tt.want {
				t.Errorf("extractThinkingTokens(%q) = %d, want %d", tt.provider, got, tt.want)
			}
		})
	}
}

func TestExtractStreamingThinkingTokens(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		data     string
		want     int64
	}{
		{
			name:     "google sse",
			provider: "google",
			data:     "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"a\"}]}}]}\n\ndata: {\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":20,\"thoughtsTokenCount\":80}}\n\n",
			want:     80,
		},
		{
			name:     "google json array",
			provider: "gemini-vertex",
			data:     `[{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10}},{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":45}}]`,
			want:     45,
		},
		{
			name:     "google clipped prefix",
			provider: "google",
			data:     `truncated":1},{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":75}}]`,
			want:     75,
		},
		{
			name:     "google clipped prefix earlier metadata supplies thoughts",
			provider: "google",
			data:     `truncated":1},{"usageMetadata":{"thoughtsTokenCount":75}},{"usageMetadata":{"candidatesTokenCount":20}}]`,
			want:     75,
		},
		{
			name:     "google clipped prefix last positive wins",
			provider: "google",
			data:     `truncated":1},{"usageMetadata":{"thoughtsTokenCount":75}},{"usageMetadata":{"candidatesTokenCount":20,"thoughtsTokenCount":120}}]`,
			want:     120,
		},
		{
			name:     "openai sse",
			provider: "openai",
			data:     "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\ndata: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":90,\"completion_tokens_details\":{\"reasoning_tokens\":70}}}\ndata: [DONE]\n",
			want:     70,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractStreamingThinkingTokens(tt.provider, []byte(tt.data)); got != tt.want {
				t.Errorf("extractStreamingThinkingTokens(%q) = %d, want %d", tt.provider, got, tt.want)
			}
		})
	}
}

func TestSpanCarriesThinkingTokens_GoogleStandardAndStreaming(t *testing.T) {
	t.Run("standard", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []any{map[string]any{
					"content": map[string]any{"parts": []any{map[string]any{"text": "ok"}}},
				}},
				"modelVersion": "gemini-2.5-flash",
				"usageMetadata": map[string]any{
					"promptTokenCount":        100,
					"cachedContentTokenCount": 40,
					"candidatesTokenCount":    10,
					"thoughtsTokenCount":      25,
					"totalTokenCount":         135,
				},
			})
		}))
		defer upstream.Close()

		submitter := &mockSubmitter{}
		p, _ := New(Config{
			Providers: []Provider{{Name: "google", UpstreamURL: upstream.URL}},
			ProjectID: "test",
		}, submitter, costcalc.New())

		mux := http.NewServeMux()
		p.RegisterRoutes(mux)
		srv := httptest.NewServer(mux)
		defer srv.Close()

		resp, err := http.Post(
			srv.URL+"/proxy/google/v1beta/models/gemini-2.5-flash:generateContent",
			"application/json",
			strings.NewReader(`{"contents":[{"parts":[{"text":"hi"}]}]}`),
		)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)

		span := firstSpan(t, submitter)
		if span.GenAI == nil {
			t.Fatal("span.GenAI is nil")
		}
		if span.GenAI.OutputTokens != 35 {
			t.Errorf("OutputTokens = %d, want 35 (10 + 25)", span.GenAI.OutputTokens)
		}
		if span.GenAI.ThinkingTokens != 25 {
			t.Errorf("ThinkingTokens = %d, want 25", span.GenAI.ThinkingTokens)
		}
		if got := span.Attributes["gen_ai.usage.thinking_tokens"]; got != "25" {
			t.Errorf("attribute gen_ai.usage.thinking_tokens = %q, want \"25\"", got)
		}
	})

	t.Run("streaming", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]}}],\"modelVersion\":\"gemini-2.5-flash\",\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":15,\"thoughtsTokenCount\":60,\"totalTokenCount\":175}}\n\n")
			flusher.Flush()
		}))
		defer upstream.Close()

		submitter := &mockSubmitter{}
		p, _ := New(Config{
			Providers: []Provider{{Name: "google", UpstreamURL: upstream.URL}},
			ProjectID: "test",
		}, submitter, costcalc.New())

		mux := http.NewServeMux()
		p.RegisterRoutes(mux)
		srv := httptest.NewServer(mux)
		defer srv.Close()

		resp, err := http.Post(
			srv.URL+"/proxy/google/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
			"application/json",
			strings.NewReader(`{"contents":[{"parts":[{"text":"hi"}]}]}`),
		)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)

		span := firstSpan(t, submitter)
		if span.GenAI == nil {
			t.Fatal("span.GenAI is nil")
		}
		if span.GenAI.OutputTokens != 75 {
			t.Errorf("OutputTokens = %d, want 75 (15 + 60)", span.GenAI.OutputTokens)
		}
		if span.GenAI.ThinkingTokens != 60 {
			t.Errorf("ThinkingTokens = %d, want 60", span.GenAI.ThinkingTokens)
		}
		if got := span.Attributes["gen_ai.usage.thinking_tokens"]; got != "60" {
			t.Errorf("attribute gen_ai.usage.thinking_tokens = %q, want \"60\"", got)
		}
	})
}

func TestExtractGoogleStreamingMetaField_IgnoresFunctionCallArgsAndReconciles(t *testing.T) {
	t.Run("complete chunk with functionCall args usageMetadata returns 0", func(t *testing.T) {
		payload := `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"usageMetadata":{"thoughtsTokenCount":75,"cachedContentTokenCount":90}}}}]}}]}`
		if got := extractStreamingThinkingTokens("google", []byte(payload)); got != 0 {
			t.Errorf("extractStreamingThinkingTokens = %d, want 0", got)
		}
		if ct := extractStreamingCacheTokens("google", []byte(payload)); ct.CacheReadTokens != 0 {
			t.Errorf("CacheReadTokens = %d, want 0", ct.CacheReadTokens)
		}
	})

	t.Run("clipped prefix ignores nested functionCall args usageMetadata", func(t *testing.T) {
		payload := `truncated":1},{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"usageMetadata":{"thoughtsTokenCount":75,"cachedContentTokenCount":90}}}}]}}]`
		if got := extractStreamingThinkingTokens("google", []byte(payload)); got != 0 {
			t.Errorf("extractStreamingThinkingTokens = %d, want 0", got)
		}
		if ct := extractStreamingCacheTokens("google", []byte(payload)); ct.CacheReadTokens != 0 {
			t.Errorf("CacheReadTokens = %d, want 0", ct.CacheReadTokens)
		}
	})

	t.Run("extractStreamInfo clamps recovered thinking tokens to outputTokens", func(t *testing.T) {
		p := &Proxy{}
		head := `truncated":1},{"usageMetadata":{"thoughtsTokenCount":75}},{"usageMetadata":{"candidatesTokenCount":20}}]`
		res := p.extractStreamInfo(Provider{Name: "google"}, "gemini-2.5-flash", nil, []byte(head), nil, false, true, int64(len(head)), "req-1")
		if res.outputTokens != 20 {
			t.Errorf("outputTokens = %d, want 20", res.outputTokens)
		}
		if res.thinkingTokens > res.outputTokens {
			t.Errorf("thinkingTokens (%d) exceeded outputTokens (%d)", res.thinkingTokens, res.outputTokens)
		}
	})

	t.Run("extractStreamInfo replaces head thinking tokens when capped tail supplies output without thoughts", func(t *testing.T) {
		p := &Proxy{}
		head := "data: {\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":5,\"thoughtsTokenCount\":75}}\n\n"
		tail := "data: {\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":20}}\n\n"
		res := p.extractStreamInfo(Provider{Name: "google"}, "gemini-2.5-flash", nil, []byte(head), []byte(tail), true, true, 12000000, "req-2")
		if res.outputTokens != 20 {
			t.Errorf("outputTokens = %d, want 20", res.outputTokens)
		}
		if res.thinkingTokens != 0 {
			t.Errorf("thinkingTokens = %d, want 0", res.thinkingTokens)
		}
	})

	t.Run("large capped Google JSON array head stays linear", func(t *testing.T) {
		var b strings.Builder
		b.WriteByte('[')
		for i := 0; i < 2000; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"candidates":[{"content":{"parts":[{"text":"chunk"}]}}]}`)
		}
		b.WriteString(`,{"candidates":[{"content":{"parts":[{"text":"trunc`)

		data := []byte(b.String())
		if got := extractStreamingThinkingTokens("google", data); got != 0 {
			t.Errorf("extractStreamingThinkingTokens = %d, want 0", got)
		}
		if ct := extractStreamingCacheTokens("google", data); ct.CacheReadTokens != 0 {
			t.Errorf("CacheReadTokens = %d, want 0", ct.CacheReadTokens)
		}
	})

	t.Run("clipped tail starting at complete object followed by comma recovers trailing usageMetadata", func(t *testing.T) {
		tail := `{"candidates":[]},{"usageMetadata":{"candidatesTokenCount":20,"thoughtsTokenCount":75,"cachedContentTokenCount":90}}]`
		if got := extractStreamingThinkingTokens("google", []byte(tail)); got != 75 {
			t.Errorf("extractStreamingThinkingTokens = %d, want 75", got)
		}
		if ct := extractStreamingCacheTokens("google", []byte(tail)); ct.CacheReadTokens != 90 {
			t.Errorf("CacheReadTokens = %d, want 90", ct.CacheReadTokens)
		}
	})

	t.Run("clipped tail starting at complete object recovers later positive value and preserves prefix fallback", func(t *testing.T) {
		laterHigher := `{"usageMetadata":{"thoughtsTokenCount":10}},{"usageMetadata":{"thoughtsTokenCount":75}}]`
		if got := extractStreamingThinkingTokens("google", []byte(laterHigher)); got != 75 {
			t.Errorf("extractStreamingThinkingTokens(laterHigher) = %d, want 75", got)
		}

		noLater := `{"usageMetadata":{"thoughtsTokenCount":10}},{"truncated`
		if got := extractStreamingThinkingTokens("google", []byte(noLater)); got != 10 {
			t.Errorf("extractStreamingThinkingTokens(noLater) = %d, want 10", got)
		}
	})
}
