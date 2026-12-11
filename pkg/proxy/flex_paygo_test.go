package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/auth"
	"github.com/candelahq/candela/pkg/costcalc"
	"github.com/candelahq/candela/pkg/storage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type capturedUpstreamReq struct {
	URL     string
	Host    string
	Path    string
	Headers http.Header
}

type threadSafeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *threadSafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *threadSafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type chanSubmitter struct {
	ch chan storage.Span
}

func newChanSubmitter() *chanSubmitter {
	return &chanSubmitter{ch: make(chan storage.Span, 32)}
}

func (s *chanSubmitter) SubmitBatch(spans []storage.Span) {
	for _, sp := range spans {
		s.ch <- sp
	}
}

func (s *chanSubmitter) waitOne(t *testing.T) {
	t.Helper()
	select {
	case <-s.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async span submission")
	}
}

func TestIsBlockedPassthroughHeader_VertexFlexHeaders(t *testing.T) {
	for _, h := range []string{
		"X-Vertex-AI-LLM-Request-Type",
		"x-vertex-ai-llm-shared-request-type",
		"X-VERTEX-AI-LLM-REQUEST-TYPE",
	} {
		if !isBlockedPassthroughHeader(h) {
			t.Errorf("isBlockedPassthroughHeader(%q) = false, want true", h)
		}
	}
}

func TestFlexPayGoPolicy_BlockedPassthroughNeverLeaks(t *testing.T) {
	var gotReqType, gotSharedType string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReqType = r.Header.Get(flexPayGoRequestTypeHeader)
		gotSharedType = r.Header.Get(flexPayGoSharedRequestTypeHeader)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2}}`)
	}))
	defer upstream.Close()

	submitter := newChanSubmitter()
	p, err := New(Config{
		Providers: []Provider{{
			Name:        "gemini-vertex",
			UpstreamURL: upstream.URL,
			PathRewriter: &VertexAIGooglePathRewriter{
				ProjectID: "proj-1",
				Region:    "us-central1",
			},
		}},
		ProjectID: "proj-1",
		PassthroughHeaders: []string{
			"X-Vertex-AI-LLM-Request-Type",
			"X-Vertex-AI-LLM-Shared-Request-Type",
		},
	}, submitter, costcalc.New())
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}

	mux := http.NewServeMux()
	p.RegisterRoutes(mux)

	req := httptest.NewRequest(http.MethodPost, "/proxy/gemini-vertex/v1beta/models/gemini-2.5-flash:generateContent",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	req = req.WithContext(auth.NewContext(req.Context(), &auth.Identity{ID: "dev-1", Email: "dev@azra.ai"}))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(flexPayGoRequestTypeHeader, "shared")
	req.Header.Set(flexPayGoSharedRequestTypeHeader, "flex")

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if gotReqType != "" || gotSharedType != "" {
		t.Errorf("Flex headers leaked via passthrough: reqType=%q, sharedType=%q", gotReqType, gotSharedType)
	}
	submitter.waitOne(t)
}

func TestFlexPayGoPolicy_SAGatedRouting(t *testing.T) {
	const (
		wikiSA  = "wiki-worker@azra-dev.iam.gserviceaccount.com"
		otherSA = "factory-worker@azra-dev.iam.gserviceaccount.com"
		human   = "builder@azra.ai"
	)

	newTestProxyWithCapture := func(region string, allowlist *auth.ServiceAccountAllowlist, allowGlobal bool) (*Proxy, *[]capturedUpstreamReq, *chanSubmitter) {
		var captured []capturedUpstreamReq
		submitter := newChanSubmitter()
		p, err := New(Config{
			Providers: []Provider{
				{
					Name:        "google",
					UpstreamURL: VertexAIUpstreamURL(region),
					PathRewriter: &VertexAIGooglePathRewriter{
						ProjectID: "azra-proj",
						Region:    region,
					},
				},
				{
					Name:        "gemini-vertex",
					UpstreamURL: VertexAIUpstreamURL(region),
					PathRewriter: &VertexAIGooglePathRewriter{
						ProjectID: "azra-proj",
						Region:    region,
					},
				},
				{
					Name:        "gemini-oai",
					UpstreamURL: VertexAIUpstreamURL(region),
					PathRewriter: &VertexAIGeminiOAIPathRewriter{
						ProjectID: "azra-proj",
						Region:    region,
					},
				},
			},
			ProjectID: "azra-proj",
		}, submitter, costcalc.New(), WithFlexPayGoPolicy(allowlist, allowGlobal))
		if err != nil {
			t.Fatalf("proxy.New: %v", err)
		}
		p.client = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				captured = append(captured, capturedUpstreamReq{
					URL:     r.URL.String(),
					Host:    r.URL.Host,
					Path:    r.URL.Path,
					Headers: r.Header.Clone(),
				})
				body := `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`
				if strings.Contains(r.URL.Path, "/chat/completions") {
					body = `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		}
		return p, &captured, submitter
	}

	allowlist := auth.NewServiceAccountAllowlist([]string{wikiSA})

	t.Run("unallowlisted callers stripped and stay on US Standard PayGo", func(t *testing.T) {
		p, captured, submitter := newTestProxyWithCapture("us", allowlist, true)
		mux := http.NewServeMux()
		p.RegisterRoutes(mux)

		for _, tc := range []struct {
			name   string
			caller *auth.Identity
		}{
			{"human user", &auth.Identity{ID: "u1", Email: human}},
			{"non-allowlisted SA", &auth.Identity{ID: "sa1", Email: otherSA}},
			{"nil caller", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				*captured = nil
				req := httptest.NewRequest(http.MethodPost, "/proxy/google/v1beta/models/gemini-2.5-flash:generateContent",
					strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
				if tc.caller != nil {
					req = req.WithContext(auth.NewContext(req.Context(), tc.caller))
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(flexPayGoRequestTypeHeader, "shared")
				req.Header.Set(flexPayGoSharedRequestTypeHeader, "flex")

				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, req)

				if rr.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
				}
				if len(*captured) != 1 {
					t.Fatalf("expected 1 upstream call, got %d", len(*captured))
				}
				up := (*captured)[0]
				if up.Host != "aiplatform.us.rep.googleapis.com" {
					t.Errorf("upstream Host = %q, want aiplatform.us.rep.googleapis.com", up.Host)
				}
				if !strings.Contains(up.Path, "/locations/us/") {
					t.Errorf("upstream Path = %q, want /locations/us/", up.Path)
				}
				if got := up.Headers.Get(flexPayGoRequestTypeHeader); got != "" {
					t.Errorf("unexpected %s = %q", flexPayGoRequestTypeHeader, got)
				}
				if got := up.Headers.Get(flexPayGoSharedRequestTypeHeader); got != "" {
					t.Errorf("unexpected %s = %q", flexPayGoSharedRequestTypeHeader, got)
				}
				submitter.waitOne(t)
			})
		}
	})

	t.Run("allowlisted SA with flexPayGoAllowGlobal=false stays on US Standard PayGo", func(t *testing.T) {
		p, captured, submitter := newTestProxyWithCapture("us-central1", allowlist, false)
		mux := http.NewServeMux()
		p.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodPost, "/proxy/gemini-vertex/v1beta/models/gemini-2.5-flash:generateContent",
			strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		req = req.WithContext(auth.NewContext(req.Context(), &auth.Identity{ID: "wiki-uid", Email: wikiSA}))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(flexPayGoRequestTypeHeader, "shared")
		req.Header.Set(flexPayGoSharedRequestTypeHeader, "FLEX")

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		up := (*captured)[0]
		if up.Host != "us-central1-aiplatform.googleapis.com" {
			t.Errorf("upstream Host = %q, want us-central1-aiplatform.googleapis.com", up.Host)
		}
		if !strings.Contains(up.Path, "/locations/us-central1/") {
			t.Errorf("upstream Path = %q, want /locations/us-central1/", up.Path)
		}
		if up.Headers.Get(flexPayGoRequestTypeHeader) != "" || up.Headers.Get(flexPayGoSharedRequestTypeHeader) != "" {
			t.Errorf("Flex headers should be stripped when allowGlobal=false on US endpoint, got %v", up.Headers)
		}
		submitter.waitOne(t)
	})

	t.Run("allowlisted SA with flexPayGoAllowGlobal=false succeeds on global provider", func(t *testing.T) {
		p, captured, submitter := newTestProxyWithCapture("global", allowlist, false)
		mux := http.NewServeMux()
		p.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodPost, "/proxy/gemini-vertex/v1beta/models/gemini-2.5-flash:generateContent",
			strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		req = req.WithContext(auth.NewContext(req.Context(), &auth.Identity{ID: "wiki-uid", Email: wikiSA}))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(flexPayGoSharedRequestTypeHeader, "flex")

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		up := (*captured)[0]
		if up.Host != "aiplatform.googleapis.com" || !strings.Contains(up.Path, "/locations/global/") {
			t.Errorf("unexpected target host=%q path=%q", up.Host, up.Path)
		}
		if got := up.Headers.Get(flexPayGoRequestTypeHeader); got != "shared" {
			t.Errorf("%s = %q, want shared", flexPayGoRequestTypeHeader, got)
		}
		if got := up.Headers.Get(flexPayGoSharedRequestTypeHeader); got != "flex" {
			t.Errorf("%s = %q, want flex", flexPayGoSharedRequestTypeHeader, got)
		}
		submitter.waitOne(t)
	})

	t.Run("allowlisted SA with flexPayGoAllowGlobal=true routes flex requests to global while normal requests stay US", func(t *testing.T) {
		p, captured, submitter := newTestProxyWithCapture("us", allowlist, true)
		mux := http.NewServeMux()
		p.RegisterRoutes(mux)

		// 1. Flex batch call on gemini-oai routes to global endpoint + Flex headers.
		flexReq := httptest.NewRequest(http.MethodPost, "/proxy/gemini-oai/v1/chat/completions",
			strings.NewReader(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"batch"}]}`))
		flexReq = flexReq.WithContext(auth.NewContext(flexReq.Context(), &auth.Identity{ID: "wiki-uid", Email: wikiSA}))
		flexReq.Header.Set("Content-Type", "application/json")
		flexReq.Header.Set(flexPayGoSharedRequestTypeHeader, "flex")

		rr1 := httptest.NewRecorder()
		mux.ServeHTTP(rr1, flexReq)
		if rr1.Code != http.StatusOK {
			t.Fatalf("flex status = %d, want 200; body=%s", rr1.Code, rr1.Body.String())
		}
		up1 := (*captured)[0]
		if up1.Host != "aiplatform.googleapis.com" {
			t.Errorf("flex Host = %q, want aiplatform.googleapis.com", up1.Host)
		}
		if up1.Path != "/v1/projects/azra-proj/locations/global/endpoints/openapi/chat/completions" {
			t.Errorf("flex Path = %q", up1.Path)
		}
		if up1.Headers.Get(flexPayGoRequestTypeHeader) != "shared" || up1.Headers.Get(flexPayGoSharedRequestTypeHeader) != "flex" {
			t.Errorf("missing Flex headers upstream: reqType=%q sharedType=%q",
				up1.Headers.Get(flexPayGoRequestTypeHeader), up1.Headers.Get(flexPayGoSharedRequestTypeHeader))
		}
		submitter.waitOne(t)

		// 2. Subsequent normal request from SAME SA without flex header stays on US endpoint with zero Flex headers.
		normReq := httptest.NewRequest(http.MethodPost, "/proxy/google/v1beta/models/gemini-2.5-flash:generateContent",
			strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"interactive"}]}]}`))
		normReq = normReq.WithContext(auth.NewContext(normReq.Context(), &auth.Identity{ID: "wiki-uid", Email: wikiSA}))
		normReq.Header.Set("Content-Type", "application/json")

		rr2 := httptest.NewRecorder()
		mux.ServeHTTP(rr2, normReq)
		if rr2.Code != http.StatusOK {
			t.Fatalf("normal status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
		}
		up2 := (*captured)[1]
		if up2.Host != "aiplatform.us.rep.googleapis.com" {
			t.Errorf("normal Host = %q, want aiplatform.us.rep.googleapis.com", up2.Host)
		}
		if !strings.Contains(up2.Path, "/locations/us/") {
			t.Errorf("normal Path = %q, want /locations/us/", up2.Path)
		}
		if up2.Headers.Get(flexPayGoRequestTypeHeader) != "" || up2.Headers.Get(flexPayGoSharedRequestTypeHeader) != "" {
			t.Errorf("normal call leaked Flex headers: %v", up2.Headers)
		}
		submitter.waitOne(t)
	})
}

func TestBuildSpan_StructuredCompletionLogCacheTokensAndZeroPII(t *testing.T) {
	origLogger := slog.Default()
	defer slog.SetDefault(origLogger)

	logBuf := &threadSafeBuffer{}
	slog.SetDefault(slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w,
				"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"secret stream answer\"}]}}],\"modelVersion\":\"gemini-2.5-flash\",\"usageMetadata\":{\"promptTokenCount\":2000,\"cachedContentTokenCount\":1500,\"candidatesTokenCount\":40}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"secret completion answer"}]}}],"modelVersion":"gemini-2.5-flash","usageMetadata":{"promptTokenCount":1000,"cachedContentTokenCount":800,"candidatesTokenCount":50}}`)
	}))
	defer upstream.Close()

	submitter := newChanSubmitter()
	p, err := New(Config{
		Providers: []Provider{{
			Name:        "google",
			UpstreamURL: upstream.URL,
			PathRewriter: &VertexAIGooglePathRewriter{
				ProjectID: "azra-proj",
				Region:    "us-central1",
			},
		}},
		ProjectID: "azra-proj",
	}, submitter, costcalc.New())
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}

	mux := http.NewServeMux()
	p.RegisterRoutes(mux)

	waitForLogByRequestID := func(t *testing.T, reqID string) (string, map[string]any) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			for _, candidate := range strings.Split(logBuf.String(), "\n") {
				if strings.Contains(candidate, `"msg":"proxy request completed"`) && strings.Contains(candidate, reqID) {
					var parsed map[string]any
					if err := json.Unmarshal([]byte(candidate), &parsed); err == nil {
						return candidate, parsed
					}
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for 'proxy request completed' log for request_id=%s; logs:\n%s", reqID, logBuf.String())
		return "", nil
	}

	// Non-streaming request.
	const stdReqID = "req-cache-log-std-001"
	reqStd := httptest.NewRequest(http.MethodPost, "/proxy/google/v1beta/models/gemini-2.5-flash:generateContent",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"secret user prompt pii"}]}]}`))
	reqStd = reqStd.WithContext(auth.NewContext(reqStd.Context(), &auth.Identity{ID: "uid-secret", Email: "private-user@example.com"}))
	reqStd.Header.Set("Content-Type", "application/json")
	reqStd.Header.Set("X-Request-ID", stdReqID)

	rrStd := httptest.NewRecorder()
	mux.ServeHTTP(rrStd, reqStd)
	if rrStd.Code != http.StatusOK {
		t.Fatalf("std status = %d, want 200; body=%s", rrStd.Code, rrStd.Body.String())
	}
	submitter.waitOne(t)

	lineStd, parsedStd := waitForLogByRequestID(t, stdReqID)
	if parsedStd["provider"] != "google" || parsedStd["model"] != "gemini-2.5-flash" || parsedStd["streaming"] != false {
		t.Errorf("unexpected metadata in std log: %v", parsedStd)
	}
	if parsedStd["prompt_tokens"] != float64(1000) || parsedStd["cache_read_tokens"] != float64(800) {
		t.Errorf("unexpected token counts in std log: %v", parsedStd)
	}
	if _, ok := parsedStd["cache_creation_tokens"]; !ok {
		t.Errorf("missing cache_creation_tokens in std log: %v", parsedStd)
	}

	// Streaming request.
	const streamReqID = "req-cache-log-stream-002"
	reqStream := httptest.NewRequest(http.MethodPost, "/proxy/google/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"secret stream prompt pii"}]}]}`))
	reqStream = reqStream.WithContext(auth.NewContext(reqStream.Context(), &auth.Identity{ID: "uid-secret", Email: "private-user@example.com"}))
	reqStream.Header.Set("Content-Type", "application/json")
	reqStream.Header.Set("X-Request-ID", streamReqID)

	rrStream := httptest.NewRecorder()
	mux.ServeHTTP(rrStream, reqStream)
	if rrStream.Code != http.StatusOK {
		t.Fatalf("stream status = %d, want 200; body=%s", rrStream.Code, rrStream.Body.String())
	}
	submitter.waitOne(t)

	lineStream, parsedStream := waitForLogByRequestID(t, streamReqID)
	if parsedStream["provider"] != "google" || parsedStream["model"] != "gemini-2.5-flash" || parsedStream["streaming"] != true {
		t.Errorf("unexpected metadata in stream log: %v", parsedStream)
	}
	if parsedStream["prompt_tokens"] != float64(2000) || parsedStream["cache_read_tokens"] != float64(1500) {
		t.Errorf("unexpected token counts in stream log: %v", parsedStream)
	}

	for _, logLine := range []string{lineStd, lineStream} {
		for _, forbidden := range []string{
			"secret user prompt pii",
			"secret completion answer",
			"secret stream prompt pii",
			"secret stream answer",
			"private-user@example.com",
			"uid-secret",
		} {
			if strings.Contains(logLine, forbidden) {
				t.Errorf("log contained forbidden content/PII %q: %s", forbidden, logLine)
			}
		}
	}
}
