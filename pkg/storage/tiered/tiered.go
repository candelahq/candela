// Package tiered implements a composite storage.TraceStore that writes to both
// hot (PostgreSQL/CNPG) and cold (Apache Doris) tiers, while routing reads by
// time range: queries strictly within HotWindowDays (default 7d) hit hot
// storage, and historical (> HotWindowDays) or cross-boundary queries hit Doris.
package tiered

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

const defaultHotWindowDays = 7

// Config configures the tiered TraceStore.
type Config struct {
	Hot           storage.TraceStore
	ColdReader    storage.SpanReader
	ColdWriter    storage.SpanWriter
	HotWindowDays int
}

// Store routes writes to hot + cold tiers and routes reads based on HotWindowDays.
type Store struct {
	hot           storage.TraceStore
	coldReader    storage.SpanReader
	coldWriter    storage.SpanWriter
	hotWindowDays int
	nowFn         func() time.Time
}

var (
	_ storage.SpanWriter = (*Store)(nil)
	_ storage.SpanReader = (*Store)(nil)
	_ storage.TraceStore = (*Store)(nil)
)

// New creates a composite tiered TraceStore. Hot must be non-nil.
func New(cfg Config) (*Store, error) {
	if cfg.Hot == nil {
		return nil, fmt.Errorf("tiered: hot TraceStore is required")
	}
	days := cfg.HotWindowDays
	if days <= 0 {
		days = defaultHotWindowDays
	}
	return &Store{
		hot:           cfg.Hot,
		coldReader:    cfg.ColdReader,
		coldWriter:    cfg.ColdWriter,
		hotWindowDays: days,
		nowFn:         func() time.Time { return time.Now().UTC() },
	}, nil
}

func (s *Store) isHotRange(startTime time.Time) bool {
	if s.coldReader == nil {
		return true
	}
	if startTime.IsZero() {
		return false
	}
	cutoff := s.nowFn().UTC().Add(-time.Duration(s.hotWindowDays) * 24 * time.Hour)
	return !startTime.UTC().Before(cutoff)
}

func (s *Store) readerForStart(startTime time.Time) storage.SpanReader {
	if s.isHotRange(startTime) {
		return s.hot
	}
	return s.coldReader
}

// IngestSpans writes spans to hot storage and (if configured) cold Stream Load.
func (s *Store) IngestSpans(ctx context.Context, spans []storage.Span) error {
	if err := s.hot.IngestSpans(ctx, spans); err != nil {
		return err
	}
	if s.coldWriter != nil {
		if err := s.coldWriter.IngestSpans(ctx, spans); err != nil {
			return fmt.Errorf("tiered cold ingest: %w", err)
		}
	}
	return nil
}

// GetTrace queries the hot tier first and falls back to cold storage when not found.
func (s *Store) GetTrace(ctx context.Context, traceID string) (*storage.Trace, error) {
	tr, err := s.hot.GetTrace(ctx, traceID)
	if err == nil {
		return tr, nil
	}
	if s.coldReader != nil && errors.Is(err, storage.ErrNotFound) {
		return s.coldReader.GetTrace(ctx, traceID)
	}
	return nil, err
}

func (s *Store) QueryTraces(ctx context.Context, q storage.TraceQuery) (*storage.TraceResult, error) {
	return s.readerForStart(q.StartTime).QueryTraces(ctx, q)
}

func (s *Store) SearchSpans(ctx context.Context, q storage.SpanQuery) (*storage.SpanResult, error) {
	return s.readerForStart(q.StartTime).SearchSpans(ctx, q)
}

func (s *Store) GetUsageSummary(ctx context.Context, q storage.UsageQuery) (*storage.UsageSummary, error) {
	return s.readerForStart(q.StartTime).GetUsageSummary(ctx, q)
}

func (s *Store) GetModelBreakdown(ctx context.Context, q storage.UsageQuery) ([]storage.ModelUsage, error) {
	return s.readerForStart(q.StartTime).GetModelBreakdown(ctx, q)
}

func (s *Store) GetUserLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.UserUsageSummary, error) {
	return s.readerForStart(q.StartTime).GetUserLeaderboard(ctx, q, limit)
}

func (s *Store) GetTenantLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.TenantUsageSummary, error) {
	return s.readerForStart(q.StartTime).GetTenantLeaderboard(ctx, q, limit)
}

func (s *Store) GetJobLeaderboard(ctx context.Context, q storage.UsageQuery, limit int) ([]storage.JobUsageSummary, error) {
	return s.readerForStart(q.StartTime).GetJobLeaderboard(ctx, q, limit)
}

func (s *Store) Ping(ctx context.Context) error {
	if err := s.hot.Ping(ctx); err != nil {
		return err
	}
	if s.coldReader != nil {
		return s.coldReader.Ping(ctx)
	}
	return nil
}

func (s *Store) Close() error {
	var errs []error
	if err := s.hot.Close(); err != nil {
		errs = append(errs, err)
	}
	if s.coldWriter != nil {
		if err := s.coldWriter.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.coldReader != nil && any(s.coldReader) != any(s.coldWriter) {
		if err := s.coldReader.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
