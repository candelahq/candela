package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/candelahq/candela/pkg/costcalc"
)

func newEnterpriseGatewayTestProxy(t *testing.T, upstreamURL string) (*Proxy, *mockSubmitter) {
	t.Helper()
	submitter := &mockSubmitter{}
	calc := costcalc.New()

	p, err := New(Config{
		Providers: []Provider{
			{
				Name:        "gemini-vertex",
				UpstreamURL: upstreamURL,
				TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "sa-token"}),
				PathRewriter: &VertexAIGooglePathRewriter{
					ProjectID: "test-proj",
					Region:    "global",
				},
			},
		},
		ProjectID:      "test-proj",
		IncludeContent: true,
	}, submitter, calc)
	if err != nil {
		t.Fatalf("proxy.New failed: %v", err)
	}
	return p, submitter
}

func TestEnterpriseGateway_GeminiVertex_SSE_HeadersAndSpan(t *testing.T) {
	var gotPath, gotQuery, gotAuth, gotUA, gotClient, gotCostCenter string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		gotClient = r.Header.Get("X-Goog-Api-Client")
		gotCostCenter = r.Header.Get("X-Cost-Center")

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w,
			"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Hello \"}]}}],\"modelVersion\":\"gemini-4-neon\"}\n\n"+
				"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"gateway\"}]}}],\"modelVersion\":\"gemini-4-neon\",\"usageMetadata\":{\"promptTokenCount\":100,\"cachedContentTokenCount\":80,\"candidatesTokenCount\":10,\"thoughtsTokenCount\":20,\"totalTokenCount\":130}}\n\n",
		)
	}))
	defer upstream.Close()

	p, submitter := newEnterpriseGatewayTestProxy(t, upstream.URL)
	mux := http.NewServeMux()
	p.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost,
		srv.URL+"/proxy/gemini-vertex/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse&key=client-key",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "antigravity/1.0")
	req.Header.Set("X-Goog-Api-Client", "agy-gateway/1.0")
	req.Header.Set("X-Cost-Center", "eng-core")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "data: ") || !strings.Contains(string(body), "gateway") {
		t.Errorf("unexpected SSE response body: %s", body)
	}

	wantPath := "/v1/projects/test-proj/locations/global/publishers/google/models/gemini-4-neon:streamGenerateContent"
	if gotPath != wantPath {
		t.Errorf("upstream path = %q, want %q", gotPath, wantPath)
	}
	if gotQuery != "alt=sse" {
		t.Errorf("upstream query = %q, want %q", gotQuery, "alt=sse")
	}
	if gotAuth != "Bearer sa-token" {
		t.Errorf("upstream Authorization = %q, want %q", gotAuth, "Bearer sa-token")
	}
	if gotUA != "antigravity/1.0" {
		t.Errorf("upstream User-Agent = %q, want %q", gotUA, "antigravity/1.0")
	}
	if gotClient != "agy-gateway/1.0" {
		t.Errorf("upstream X-Goog-Api-Client = %q, want %q", gotClient, "agy-gateway/1.0")
	}
	if gotCostCenter != "eng-core" {
		t.Errorf("upstream X-Cost-Center = %q, want %q", gotCostCenter, "eng-core")
	}

	for i := 0; i < 50; i++ {
		if len(submitter.getSpans()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	spans := submitter.getSpans()
	if len(spans) != 1 {
		t.Fatalf("spans count = %d, want 1", len(spans))
	}
	span := spans[0]
	if span.GenAI == nil {
		t.Fatal("span.GenAI is nil")
	}
	if span.GenAI.Model != "gemini-4-neon" {
		t.Errorf("span model = %q, want gemini-4-neon", span.GenAI.Model)
	}
	if span.GenAI.OutputContent != "Hello gateway" {
		t.Errorf("span output = %q, want %q", span.GenAI.OutputContent, "Hello gateway")
	}
	if span.GenAI.OutputTokens != 30 {
		t.Errorf("span outputTokens = %d, want 30", span.GenAI.OutputTokens)
	}
	if span.GenAI.CacheReadTokens != 80 {
		t.Errorf("span cacheReadTokens = %d, want 80", span.GenAI.CacheReadTokens)
	}
	if span.GenAI.PromptTokens != 100 {
		t.Errorf("span promptTokens = %d, want 100", span.GenAI.PromptTokens)
	}
}

func TestEnterpriseGateway_GeminiVertex_V1Beta1Preserved(t *testing.T) {
	var gotPath, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]}}]}\n\n")
	}))
	defer upstream.Close()

	p, _ := newEnterpriseGatewayTestProxy(t, upstream.URL)
	mux := http.NewServeMux()
	p.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Post(
		srv.URL+"/proxy/gemini-vertex/v1beta1/projects/other/locations/global/publishers/google/models/gemini-4-neon:streamGenerateContent?alt=sse",
		"application/json",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	wantPath := "/v1beta1/projects/test-proj/locations/global/publishers/google/models/gemini-4-neon:streamGenerateContent"
	if gotPath != wantPath {
		t.Errorf("upstream path = %q, want %q", gotPath, wantPath)
	}
	if gotQuery != "alt=sse" {
		t.Errorf("upstream query = %q, want alt=sse", gotQuery)
	}
}

func TestEnterpriseGateway_GeminiVertex_CountTokens(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"totalTokens":42}`)
	}))
	defer upstream.Close()

	p, submitter := newEnterpriseGatewayTestProxy(t, upstream.URL)
	mux := http.NewServeMux()
	p.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Post(
		srv.URL+"/proxy/gemini-vertex/v1beta/models/gemini-4-neon:countTokens",
		"application/json",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
	)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	wantPath := "/v1/projects/test-proj/locations/global/publishers/google/models/gemini-4-neon:countTokens"
	if gotPath != wantPath {
		t.Errorf("upstream path = %q, want %q", gotPath, wantPath)
	}
	if strings.TrimSpace(string(body)) != `{"totalTokens":42}` {
		t.Errorf("body = %s, want {\"totalTokens\":42}", body)
	}

	time.Sleep(50 * time.Millisecond)
	if spans := submitter.getSpans(); len(spans) != 0 {
		t.Errorf("countTokens should submit 0 spans, got %d", len(spans))
	}
}

func TestEnterpriseGateway_GeminiVertex_TelemetryStub(t *testing.T) {
	upstreamCalled := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	p, submitter := newEnterpriseGatewayTestProxy(t, upstream.URL)
	mux := http.NewServeMux()
	p.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Post(
		srv.URL+"/proxy/gemini-vertex/v1beta:recordMetrics",
		"application/json",
		strings.NewReader(`{"events":[]}`),
	)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if upstreamCalled {
		t.Error("upstream should not be called for telemetry stub")
	}
	if strings.TrimSpace(string(body)) != "{}" {
		t.Errorf("body = %q, want {}", body)
	}
	if resp.Header.Get("X-Request-ID") == "" {
		t.Error("expected X-Request-ID header on telemetry stub response")
	}

	time.Sleep(50 * time.Millisecond)
	if spans := submitter.getSpans(); len(spans) != 0 {
		t.Errorf("telemetry stub should submit 0 spans, got %d", len(spans))
	}
}

func TestEnterpriseGateway_MaxRequestBodyBytes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`)
	}))
	defer upstream.Close()

	defaultProxy, _ := newEnterpriseGatewayTestProxy(t, upstream.URL)
	if defaultProxy.MaxRequestBodyBytes() != DefaultMaxRequestBodyBytes {
		t.Fatalf("default MaxRequestBodyBytes = %d, want %d", defaultProxy.MaxRequestBodyBytes(), DefaultMaxRequestBodyBytes)
	}

	submitter := &mockSubmitter{}
	p, err := New(Config{
		Providers: []Provider{
			{
				Name:        "gemini-vertex",
				UpstreamURL: upstream.URL,
				TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "sa-token"}),
				PathRewriter: &VertexAIGooglePathRewriter{
					ProjectID: "test-proj",
					Region:    "global",
				},
			},
		},
		ProjectID:           "test-proj",
		MaxRequestBodyBytes: 256,
	}, submitter, costcalc.New())
	if err != nil {
		t.Fatalf("proxy.New failed: %v", err)
	}

	mux := http.NewServeMux()
	p.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	smallPayload := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	respSmall, err := http.Post(srv.URL+"/proxy/gemini-vertex/v1beta/models/gemini-4-neon:generateContent", "application/json", strings.NewReader(smallPayload))
	if err != nil {
		t.Fatalf("small request failed: %v", err)
	}
	_ = respSmall.Body.Close()
	if respSmall.StatusCode != http.StatusOK {
		t.Fatalf("small request status = %d, want 200", respSmall.StatusCode)
	}

	largePayload := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"%s"}]}]}`, strings.Repeat("a", 300))
	respLarge, err := http.Post(srv.URL+"/proxy/gemini-vertex/v1beta/models/gemini-4-neon:generateContent", "application/json", strings.NewReader(largePayload))
	if err != nil {
		t.Fatalf("large request failed: %v", err)
	}
	_ = respLarge.Body.Close()
	if respLarge.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("large request status = %d, want 413", respLarge.StatusCode)
	}
}

func TestEnterpriseGateway_PassthroughHeadersAndBlocklist(t *testing.T) {
	var gotBU, gotTeam, gotCookie, gotAuth, gotCandela, gotIAP, gotTraceparent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBU = r.Header.Get("X-Corporate-BU")
		gotTeam = r.Header.Get("X-Team-ID")
		gotCookie = r.Header.Get("Cookie")
		gotAuth = r.Header.Get("Authorization")
		gotCandela = r.Header.Get("X-Candela-Auth")
		gotIAP = r.Header.Get("X-Goog-IAP-JWT-Assertion")
		gotTraceparent = r.Header.Get("Traceparent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`)
	}))
	defer upstream.Close()

	p, err := New(Config{
		Providers: []Provider{
			{
				Name:        "gemini-vertex",
				UpstreamURL: upstream.URL,
				TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "sa-token"}),
				PathRewriter: &VertexAIGooglePathRewriter{
					ProjectID: "test-proj",
					Region:    "global",
				},
			},
		},
		ProjectID: "test-proj",
		PassthroughHeaders: []string{
			"x-corporate-bu",
			" X-Team-Id ",
			"Authorization",
			"Cookie",
			"Host",
			"X-Candela-Auth",
			"X-Goog-IAP-JWT-Assertion",
			"Traceparent",
		},
	}, &mockSubmitter{}, costcalc.New())
	if err != nil {
		t.Fatalf("proxy.New failed: %v", err)
	}

	mux := http.NewServeMux()
	p.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/proxy/gemini-vertex/v1beta/models/gemini-4-neon:generateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Corporate-BU", "ai-platforms")
	req.Header.Set("X-Team-ID", "team-core")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("Authorization", "Bearer client-secret")
	req.Header.Set("X-Candela-Auth", "Bearer internal-jwt")
	req.Header.Set("X-Goog-IAP-JWT-Assertion", "iap-jwt")
	req.Header.Set("Traceparent", "00-11111111111111111111111111111111-2222222222222222-01")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotBU != "ai-platforms" {
		t.Errorf("X-Corporate-BU = %q, want %q", gotBU, "ai-platforms")
	}
	if gotTeam != "team-core" {
		t.Errorf("X-Team-ID = %q, want %q", gotTeam, "team-core")
	}
	if gotCookie != "" {
		t.Errorf("Cookie leaked upstream: %q", gotCookie)
	}
	if gotCandela != "" {
		t.Errorf("X-Candela-Auth leaked upstream: %q", gotCandela)
	}
	if gotIAP != "" {
		t.Errorf("X-Goog-IAP-JWT-Assertion leaked upstream: %q", gotIAP)
	}
	if gotAuth != "Bearer sa-token" {
		t.Errorf("Authorization = %q, want managed SA token (client Authorization must be blocked)", gotAuth)
	}
	if gotTraceparent == "00-11111111111111111111111111111111-2222222222222222-01" || gotTraceparent == "" {
		t.Errorf("Traceparent should be rewritten by proxy, got %q", gotTraceparent)
	}
}

func TestEnterpriseGateway_PassthroughHeaders_MultiValueAndConnectionHopByHop(t *testing.T) {
	if !isBlockedPassthroughHeader("Proxy-Connection") {
		t.Fatal("Proxy-Connection should be blocked as a hop-by-hop passthrough header")
	}

	var gotTeamIDs, gotCostCenters, gotHopMetadata []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTeamIDs = r.Header.Values("X-Team-Id")
		gotCostCenters = r.Header.Values("X-Cost-Center")
		gotHopMetadata = r.Header.Values("X-Hop-Metadata")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`)
	}))
	defer upstream.Close()

	p, err := New(Config{
		Providers: []Provider{
			{
				Name:        "gemini-vertex",
				UpstreamURL: upstream.URL,
				TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "sa-token"}),
				PathRewriter: &VertexAIGooglePathRewriter{
					ProjectID: "test-proj",
					Region:    "global",
				},
			},
		},
		ProjectID: "test-proj",
		PassthroughHeaders: []string{
			"X-Team-Id",
			"X-Cost-Center",
			"X-Hop-Metadata",
		},
	}, &mockSubmitter{}, costcalc.New())
	if err != nil {
		t.Fatalf("proxy.New failed: %v", err)
	}

	mux := http.NewServeMux()
	p.RegisterRoutes(mux)

	t.Run("multi-value preserved and built-in not duplicated", func(t *testing.T) {
		gotTeamIDs, gotCostCenters, gotHopMetadata = nil, nil, nil
		req := httptest.NewRequest(http.MethodPost, "/proxy/gemini-vertex/v1beta/models/gemini-4-neon:generateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Add("X-Team-Id", "team-a")
		req.Header.Add("X-Team-Id", "team-b")
		req.Header.Add("X-Cost-Center", "cc-100")
		req.Header.Set("X-Hop-Metadata", "allowed-when-not-in-connection")

		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		if !slices.Equal(gotTeamIDs, []string{"team-a", "team-b"}) {
			t.Errorf("X-Team-Id = %v, want [team-a team-b]", gotTeamIDs)
		}
		if !slices.Equal(gotCostCenters, []string{"cc-100"}) {
			t.Errorf("X-Cost-Center = %v, want single value [cc-100] without duplicate", gotCostCenters)
		}
		if !slices.Equal(gotHopMetadata, []string{"allowed-when-not-in-connection"}) {
			t.Errorf("X-Hop-Metadata = %v, want [allowed-when-not-in-connection]", gotHopMetadata)
		}
	})

	t.Run("connection-nominated headers stripped case-insensitively", func(t *testing.T) {
		gotTeamIDs, gotCostCenters, gotHopMetadata = nil, nil, nil
		req := httptest.NewRequest(http.MethodPost, "/proxy/gemini-vertex/v1beta/models/gemini-4-neon:generateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Add("Connection", "x-hop-metadata")
		req.Header.Add("Connection", "X-Other, x-cost-center")
		req.Header.Add("X-Team-Id", "team-a")
		req.Header.Set("X-Cost-Center", "cc-100")
		req.Header.Set("X-Hop-Metadata", "should-be-stripped")

		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		if !slices.Equal(gotTeamIDs, []string{"team-a"}) {
			t.Errorf("X-Team-Id = %v, want [team-a]", gotTeamIDs)
		}
		if len(gotHopMetadata) != 0 {
			t.Errorf("X-Hop-Metadata nominated by Connection leaked upstream: %v", gotHopMetadata)
		}
		if len(gotCostCenters) != 0 {
			t.Errorf("X-Cost-Center nominated by Connection leaked upstream: %v", gotCostCenters)
		}
	})
}
