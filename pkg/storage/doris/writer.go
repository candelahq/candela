package doris

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

const (
	defaultFlushInterval = 15 * time.Second
	defaultFlushRows     = 5000
	defaultFlushBytes    = 8 * 1024 * 1024 // 8 MiB
	// Candela already coalesces batches client-side (15s / 5,000 rows / 8 MiB).
	// Default to sync_mode to avoid Doris BE async WAL replay failures on complex
	// MAP columns (e.g. labels) that stall ingestion with [E-217].
	defaultGroupCommit    = "sync_mode"
	defaultRequestTimeout = 30 * time.Second
)

// WriterConfig configures the Apache Doris Stream Load SpanWriter.
type WriterConfig struct {
	FEURL                string        `yaml:"fe_url"`
	Database             string        `yaml:"database"` // default: "candela"
	Table                string        `yaml:"table"`    // default: "llm_spans"
	Username             string        `yaml:"username"`
	Password             string        `yaml:"password"`
	AllowedBEHostPattern string        `yaml:"allowed_be_host_pattern"` // e.g. "*.doris.svc.cluster.local:8040"
	FlushInterval        time.Duration `yaml:"flush_interval"`          // default: 15s
	FlushRows            int           `yaml:"flush_rows"`              // default: 5000
	FlushBytes           int           `yaml:"flush_bytes"`             // default: 8 MiB
	GroupCommit          string        `yaml:"group_commit"`            // default: "sync_mode"
	RequestTimeout       time.Duration `yaml:"request_timeout"`         // default: 30s
}

// Writer implements storage.SpanWriter using Apache Doris HTTP Stream Load with
// a client-side coalescer (15s / 5,000 rows / 8 MiB NDJSON) and safe Basic Auth
// forwarding across FE -> BE 307 redirects.
type Writer struct {
	cfg           WriterConfig
	streamLoadURL string
	authHeader    string
	feHostPort    string
	httpClient    *http.Client

	mu        sync.Mutex
	buf       bytes.Buffer
	rowCount  int
	closed    bool
	flushSem  chan struct{}
	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

var _ storage.SpanWriter = (*Writer)(nil)

// NewWriter creates a Doris Stream Load SpanWriter and starts its background flush loop.
func NewWriter(cfg WriterConfig) (*Writer, error) {
	if strings.TrimSpace(cfg.FEURL) == "" {
		return nil, fmt.Errorf("doris writer: fe_url is required")
	}
	parsedFE, err := url.Parse(strings.TrimRight(cfg.FEURL, "/"))
	if err != nil || parsedFE.Scheme == "" || parsedFE.Host == "" {
		return nil, fmt.Errorf("doris writer: invalid fe_url %q", cfg.FEURL)
	}

	db, err := streamLoadDBName(cfg.Database)
	if err != nil {
		return nil, err
	}
	table := cfg.Table
	if table == "" {
		table = "llm_spans"
	}
	if !identPartRe.MatchString(table) {
		return nil, fmt.Errorf("doris writer: invalid table name %q", table)
	}

	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultFlushInterval
	}
	if cfg.FlushRows <= 0 {
		cfg.FlushRows = defaultFlushRows
	}
	if cfg.FlushBytes <= 0 {
		cfg.FlushBytes = defaultFlushBytes
	}
	if cfg.GroupCommit == "" {
		cfg.GroupCommit = defaultGroupCommit
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequestTimeout
	}

	authHdr := ""
	if cfg.Username != "" || cfg.Password != "" {
		creds := base64.StdEncoding.EncodeToString([]byte(cfg.Username + ":" + cfg.Password))
		authHdr = "Basic " + creds
	}

	w := &Writer{
		cfg:           cfg,
		streamLoadURL: fmt.Sprintf("%s/api/%s/%s/_stream_load", parsedFE.String(), db, table),
		authHeader:    authHdr,
		feHostPort:    parsedFE.Host,
		flushSem:      make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
	}

	w.httpClient = &http.Client{
		Timeout: cfg.RequestTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("doris stream load: stopped after %d redirects", len(via))
			}
			if len(via) > 0 && strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("doris stream load: refusing https-to-%s redirect downgrade", req.URL.Scheme)
			}
			if !w.isAllowedRedirectTarget(req.URL.Host) {
				return fmt.Errorf("doris stream load: redirect to disallowed host %q", req.URL.Host)
			}
			if w.authHeader != "" {
				req.Header.Set("Authorization", w.authHeader)
			}
			req.Header.Set("Expect", "100-continue")
			return nil
		},
	}

	w.wg.Add(1)
	go w.flushLoop()

	return w, nil
}

func (w *Writer) isAllowedRedirectTarget(hostPort string) bool {
	pattern := strings.TrimSpace(w.cfg.AllowedBEHostPattern)
	if pattern == "" {
		return strings.EqualFold(hostPort, w.feHostPort)
	}
	for _, p := range strings.Split(pattern, ",") {
		p = strings.TrimSpace(p)
		if p != "" && matchHostPattern(hostPort, p) {
			return true
		}
	}
	return false
}

// matchHostPattern matches a URL Host ("host" or "host:port") against a pattern
// such as "*.doris.svc.cluster.local:8040", "*.doris.svc.cluster.local", or "127.0.0.1:*".
func matchHostPattern(hostPort, pattern string) bool {
	targetHost, targetPort := splitHostPortOptional(hostPort)
	patHost, patPort := splitHostPortOptional(pattern)

	if targetHost == "" || patHost == "" {
		return false
	}

	if patPort != "" && patPort != "*" {
		if targetPort != patPort {
			return false
		}
	}

	targetHost = strings.ToLower(targetHost)
	patHost = strings.ToLower(patHost)

	if strings.HasPrefix(patHost, "*.") {
		suffix := patHost[1:] // ".doris.svc.cluster.local"
		return len(targetHost) > len(suffix) && strings.HasSuffix(targetHost, suffix)
	}
	return targetHost == patHost
}

func splitHostPortOptional(hp string) (string, string) {
	if strings.Contains(hp, ":") {
		if h, p, err := net.SplitHostPort(hp); err == nil {
			return h, p
		}
	}
	return hp, ""
}

func encodeBatchNDJSON(spans []storage.Span) ([]byte, error) {
	var encoded bytes.Buffer
	for _, sp := range spans {
		line, err := encodeNDJSONLine(sp)
		if err != nil {
			return nil, fmt.Errorf("doris writer: encoding span %s: %w", sp.SpanID, err)
		}
		encoded.Write(line)
		encoded.WriteByte('\n')
	}
	return encoded.Bytes(), nil
}

// IngestSpans buffers spans in the NDJSON coalescer and flushes immediately
// when row or byte thresholds are reached.
func (w *Writer) IngestSpans(ctx context.Context, spans []storage.Span) error {
	if len(spans) == 0 {
		return nil
	}

	encoded, err := encodeBatchNDJSON(spans)
	if err != nil {
		return err
	}

	var payload []byte
	var rows int
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return fmt.Errorf("doris writer: closed")
	}
	w.buf.Write(encoded)
	w.rowCount += len(spans)
	if w.rowCount >= w.cfg.FlushRows || w.buf.Len() >= w.cfg.FlushBytes {
		payload, rows = w.drainLocked()
	}
	w.mu.Unlock()

	if len(payload) > 0 {
		return w.sendWithLock(ctx, payload, rows, w.cfg.GroupCommit)
	}
	return nil
}

// SendBatchSync encodes spans into NDJSON and sends them directly via Doris Stream
// Load ("sync_mode") without buffering or requeuing on failure. Used by
// BackfillWorker so failed retries never append duplicate spans into w.buf.
func (w *Writer) SendBatchSync(ctx context.Context, spans []storage.Span) error {
	if len(spans) == 0 {
		return nil
	}

	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return fmt.Errorf("doris writer: closed")
	}

	payload, err := encodeBatchNDJSON(spans)
	if err != nil {
		return err
	}

	if err := w.acquireFlushSem(ctx); err != nil {
		return err
	}
	defer w.releaseFlushSem()

	return w.sendStreamLoad(ctx, payload, "sync_mode")
}

// Flush immediately sends any buffered spans via Doris Stream Load, serializing
// behind any in-flight flush so callers do not return before prior sends finish.
func (w *Writer) Flush(ctx context.Context) error {
	return w.FlushWithGroupCommit(ctx, w.cfg.GroupCommit)
}

// FlushWithGroupCommit flushes buffered spans using an explicit group_commit header
// (e.g., "sync_mode" for durable backfill cursor advancement).
func (w *Writer) FlushWithGroupCommit(ctx context.Context, groupCommit string) error {
	if err := w.acquireFlushSem(ctx); err != nil {
		return err
	}
	defer w.releaseFlushSem()

	w.mu.Lock()
	payload, rows := w.drainLocked()
	w.mu.Unlock()
	if len(payload) == 0 {
		return nil
	}
	if err := w.sendStreamLoad(ctx, payload, groupCommit); err != nil {
		w.requeue(payload, rows)
		return err
	}
	return nil
}

func (w *Writer) drainLocked() ([]byte, int) {
	if w.buf.Len() == 0 {
		w.rowCount = 0
		return nil, 0
	}
	out := make([]byte, w.buf.Len())
	copy(out, w.buf.Bytes())
	rows := w.rowCount
	w.buf.Reset()
	w.rowCount = 0
	return out, rows
}

func (w *Writer) requeue(payload []byte, rows int) {
	if len(payload) == 0 {
		return
	}
	maxBuf := 4 * w.cfg.FlushBytes
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len()+len(payload) > maxBuf {
		slog.Warn("doris writer: dropping failed payload (buffer cap exceeded)",
			"payload_bytes", len(payload), "buffered_bytes", w.buf.Len(), "max_bytes", maxBuf)
		return
	}
	if w.buf.Len() == 0 {
		w.buf.Write(payload)
	} else {
		existing := make([]byte, w.buf.Len())
		copy(existing, w.buf.Bytes())
		w.buf.Reset()
		w.buf.Write(payload)
		w.buf.Write(existing)
	}
	w.rowCount += rows
}

func (w *Writer) acquireFlushSem(ctx context.Context) error {
	select {
	case w.flushSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *Writer) releaseFlushSem() {
	<-w.flushSem
}

func (w *Writer) sendWithLock(ctx context.Context, payload []byte, rows int, groupCommit string) error {
	if err := w.acquireFlushSem(ctx); err != nil {
		w.requeue(payload, rows)
		return err
	}
	defer w.releaseFlushSem()
	if err := w.sendStreamLoad(ctx, payload, groupCommit); err != nil {
		w.requeue(payload, rows)
		return err
	}
	return nil
}

type streamLoadResp struct {
	Status   string `json:"Status"`
	Message  string `json:"Message"`
	ErrorURL string `json:"ErrorURL"`
}

func (w *Writer) sendStreamLoad(ctx context.Context, payload []byte, groupCommit string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, w.streamLoadURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("doris stream load: creating request: %w", err)
	}
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	}
	if w.authHeader != "" {
		req.Header.Set("Authorization", w.authHeader)
	}
	req.Header.Set("Expect", "100-continue")
	req.Header.Set("format", "json")
	req.Header.Set("read_json_by_line", "true")
	if groupCommit == "" {
		groupCommit = w.cfg.GroupCommit
	}
	if groupCommit != "" {
		req.Header.Set("group_commit", groupCommit)
	}
	req.Header.Set("Content-Type", "application/x-ndjson")

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("doris stream load: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("doris stream load: reading response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("doris stream load: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}

	var parsed streamLoadResp
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
		return fmt.Errorf("doris stream load: invalid JSON response: %w", err)
	}
	if !strings.EqualFold(parsed.Status, "Success") && !strings.EqualFold(parsed.Status, "Publish Timeout") {
		return fmt.Errorf("doris stream load: status=%q message=%s error_url=%s", parsed.Status, parsed.Message, parsed.ErrorURL)
	}
	return nil
}

func (w *Writer) flushLoop() {
	defer w.wg.Done()
	ticker := time.NewTicker(w.cfg.FlushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-w.stopCh:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), w.cfg.RequestTimeout)
			if err := w.Flush(ctx); err != nil {
				slog.Warn("doris writer: periodic flush failed", "error", err)
			}
			cancel()
		}
	}
}

// Close stops the periodic flusher, flushes remaining buffered spans, and closes idle connections.
func (w *Writer) Close() error {
	var flushErr error
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()

		close(w.stopCh)
		w.wg.Wait()

		ctx, cancel := context.WithTimeout(context.Background(), w.cfg.RequestTimeout)
		defer cancel()
		flushErr = w.Flush(ctx)
		w.httpClient.CloseIdleConnections()
	})
	return flushErr
}
