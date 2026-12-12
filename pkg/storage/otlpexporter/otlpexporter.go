package otlpexporter

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/candelahq/candela/pkg/storage"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"golang.org/x/oauth2"
)

var _ storage.SpanWriter = (*Writer)(nil)

// Config holds OTLP export configuration.
type Config struct {
	Endpoint       string            `yaml:"endpoint"`        // e.g. "http://localhost:4318"
	Protocol       string            `yaml:"protocol"`        // "http" (default) or "grpc"
	Headers        map[string]string `yaml:"headers"`         // optional static headers
	Insecure       bool              `yaml:"insecure"`        // skip TLS verification
	Compression    string            `yaml:"compression"`     // "gzip" (default) or "none"
	TimeoutSec     int               `yaml:"timeout_sec"`     // per-export timeout (default: 30)
	IncludeContent bool              `yaml:"include_content"` // default: false (Zero-PHI)

	// TokenSource provides auto-refreshing OAuth2 tokens for authentication.
	// When set, a fresh token is injected via the Authorization header on every
	// request, replacing any static "Authorization" entry in Headers.
	// This prevents token expiry (e.g. GCP access tokens expire after ~1 hour).
	TokenSource oauth2.TokenSource `yaml:"-"`
}

// Writer exports Candela spans as OTLP traces to any OTel-compatible backend.
type Writer struct {
	client         otlptrace.Client
	timeout        time.Duration
	includeContent bool
}

func applyOTLPEnvDefaults(cfg *Config) (endpointFromGenericEnv bool) {
	if cfg.Endpoint == "" {
		if v := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"); v != "" {
			cfg.Endpoint = v
		} else if v := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); v != "" {
			cfg.Endpoint = v
			endpointFromGenericEnv = true
		}
	}
	if cfg.Protocol == "" {
		if v := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"); v != "" {
			cfg.Protocol = v
		} else if v := os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"); v != "" {
			cfg.Protocol = v
		}
		if strings.EqualFold(cfg.Protocol, "http/protobuf") || strings.EqualFold(cfg.Protocol, "http/json") {
			cfg.Protocol = "http"
		}
	}
	if len(cfg.Headers) == 0 {
		rawHdrs := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS")
		if rawHdrs == "" {
			rawHdrs = os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")
		}
		if rawHdrs != "" {
			cfg.Headers = parseOTLPHeadersEnv(rawHdrs)
		}
	}
	if cfg.Compression == "" {
		if v := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION"); v != "" {
			cfg.Compression = v
		} else if v := os.Getenv("OTEL_EXPORTER_OTLP_COMPRESSION"); v != "" {
			cfg.Compression = v
		}
	}
	if cfg.TimeoutSec <= 0 {
		rawTimeout := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT")
		if rawTimeout == "" {
			rawTimeout = os.Getenv("OTEL_EXPORTER_OTLP_TIMEOUT")
		}
		if rawTimeout != "" {
			if ms, err := strconv.Atoi(strings.TrimSpace(rawTimeout)); err == nil && ms > 0 {
				sec := (ms + 999) / 1000
				cfg.TimeoutSec = sec
			}
		}
	}
	return endpointFromGenericEnv
}

func parseOTLPHeadersEnv(raw string) map[string]string {
	out := make(map[string]string)
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.TrimSpace(kv[0])
		v := strings.TrimSpace(kv[1])
		if unescaped, err := url.PathUnescape(v); err == nil {
			v = unescaped
		}
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// New creates a new OTLP span writer.
func New(ctx context.Context, cfg Config) (*Writer, error) {
	endpointFromGenericEnv := applyOTLPEnvDefaults(&cfg)
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("otlpexporter: endpoint is required")
	}
	if cfg.Protocol == "" {
		cfg.Protocol = "http"
	}
	if cfg.Compression == "" {
		cfg.Compression = "gzip"
	}
	if cfg.TimeoutSec <= 0 {
		cfg.TimeoutSec = 30
	}

	timeout := time.Duration(cfg.TimeoutSec) * time.Second

	var client otlptrace.Client
	var err error

	switch cfg.Protocol {
	case "http":
		client, err = newHTTPClient(cfg, endpointFromGenericEnv)
	case "grpc":
		return nil, fmt.Errorf("otlpexporter: gRPC support not yet implemented (use protocol: http)")
	default:
		return nil, fmt.Errorf("otlpexporter: unsupported protocol %q (use \"http\" or \"grpc\")", cfg.Protocol)
	}
	if err != nil {
		return nil, fmt.Errorf("otlpexporter: creating client: %w", err)
	}

	// Start the client (establishes connections).
	if err := client.Start(ctx); err != nil {
		return nil, fmt.Errorf("otlpexporter: starting client: %w", err)
	}

	slog.Info("📡 OTLP span exporter initialized",
		"endpoint", cfg.Endpoint,
		"protocol", cfg.Protocol,
		"compression", cfg.Compression,
		"timeout_sec", cfg.TimeoutSec,
		"include_content", cfg.IncludeContent)

	return &Writer{
		client:         client,
		timeout:        timeout,
		includeContent: cfg.IncludeContent,
	}, nil
}

// IngestSpans converts Candela spans to OTLP format and exports them.
func (w *Writer) IngestSpans(ctx context.Context, spans []storage.Span) error {
	if len(spans) == 0 {
		return nil
	}

	// Apply per-export timeout to avoid blocking the processor fan-out.
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	resourceSpans := spansToResourceSpans(spans, w.includeContent)

	if err := w.client.UploadTraces(ctx, resourceSpans); err != nil {
		return fmt.Errorf("otlpexporter: upload failed: %w", err)
	}

	slog.Debug("otlp: exported spans", "count", len(spans))
	return nil
}

// Close shuts down the OTLP client, flushing any pending data.
func (w *Writer) Close() error {
	if w.client == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), w.timeout)
	defer cancel()
	return w.client.Stop(ctx)
}

// newHTTPClient creates an OTLP/HTTP trace client.
func newHTTPClient(cfg Config, endpointFromGenericEnv bool) (otlptrace.Client, error) {
	endpoint := cfg.Endpoint
	if u, err := url.Parse(endpoint); err == nil {
		if endpointFromGenericEnv {
			trimmed := strings.TrimRight(u.Path, "/")
			if !strings.HasSuffix(trimmed, "/v1/traces") {
				u.Path = trimmed + "/v1/traces"
				endpoint = u.String()
			}
		} else if u.Path == "" || u.Path == "/" {
			u.Path = "/v1/traces"
			endpoint = u.String()
		}
	}

	opts := []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(endpoint),
	}

	if cfg.Insecure {
		opts = append(opts, otlptracehttp.WithInsecure())
	}

	if len(cfg.Headers) > 0 {
		opts = append(opts, otlptracehttp.WithHeaders(cfg.Headers))
	}

	switch cfg.Compression {
	case "none":
		opts = append(opts, otlptracehttp.WithCompression(otlptracehttp.NoCompression))
	case "gzip":
		opts = append(opts, otlptracehttp.WithCompression(otlptracehttp.GzipCompression))
	default:
		slog.Warn("otlpexporter: unsupported compression type, defaulting to gzip", "type", cfg.Compression)
		opts = append(opts, otlptracehttp.WithCompression(otlptracehttp.GzipCompression))
	}

	// When a TokenSource is provided, inject a custom HTTP client that
	// refreshes the Authorization header on every request.
	if cfg.TokenSource != nil {
		opts = append(opts, otlptracehttp.WithHTTPClient(&http.Client{
			Transport: &tokenTransport{
				base:   http.DefaultTransport,
				source: oauth2.ReuseTokenSource(nil, cfg.TokenSource),
			},
		}))
	}

	return otlptracehttp.NewClient(opts...), nil
}

// tokenTransport is an http.RoundTripper that injects a fresh OAuth2 token
// on every outgoing request. This prevents token expiry for long-running
// exporters (GCP access tokens expire after ~1 hour).
type tokenTransport struct {
	base   http.RoundTripper
	source oauth2.TokenSource
}

func (t *tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.source.Token()
	if err != nil {
		return nil, fmt.Errorf("otlpexporter: refreshing auth token: %w", err)
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", token.Type()+" "+token.AccessToken)
	return t.base.RoundTrip(req)
}
