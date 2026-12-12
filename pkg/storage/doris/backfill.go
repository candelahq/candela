package doris

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/candelahq/candela/pkg/storage"
	"github.com/candelahq/candela/pkg/storage/postgres"
)

// HotSpanSource reads hot spans incrementally and tracks the Doris sync cursor.
type HotSpanSource interface {
	GetDorisSyncCursor(ctx context.Context, cursorID string) (*postgres.SyncCursor, error)
	UpdateDorisSyncCursor(ctx context.Context, cursorID string, cursor postgres.SyncCursor) error
	ReadSpansAfterCursor(ctx context.Context, cursor postgres.SyncCursor, limit int) ([]storage.Span, error)
}

// BackfillTarget ingests spans into Doris and flushes synchronously before cursor advancement.
type BackfillTarget interface {
	IngestSpans(ctx context.Context, spans []storage.Span) error
	Flush(ctx context.Context) error
}

// BackfillConfig configures the CNPG -> Doris incremental backfill worker.
type BackfillConfig struct {
	CursorID     string
	PollInterval time.Duration
	BatchSize    int
}

// BackfillWorker incrementally syncs hot spans from CNPG to Doris and advances
// doris_sync_cursor only after Doris Stream Load commits.
type BackfillWorker struct {
	source   HotSpanSource
	target   BackfillTarget
	cursorID string
	interval time.Duration
	batch    int

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewBackfillWorker creates a new CNPG -> Doris backfill worker.
func NewBackfillWorker(source HotSpanSource, target BackfillTarget, cfg BackfillConfig) *BackfillWorker {
	if cfg.CursorID == "" {
		cfg.CursorID = "default"
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 30 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 5000
	}
	return &BackfillWorker{
		source:   source,
		target:   target,
		cursorID: cfg.CursorID,
		interval: cfg.PollInterval,
		batch:    cfg.BatchSize,
		stopCh:   make(chan struct{}),
	}
}

// Start begins the background backfill polling loop.
func (w *BackfillWorker) Start() {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(w.interval)
		defer ticker.Stop()

		for {
			select {
			case <-w.stopCh:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				if _, err := w.RunOnce(ctx); err != nil {
					slog.Warn("doris backfill: sync iteration failed", "error", err)
				}
				cancel()
			}
		}
	}()
}

// Stop stops the background polling loop and waits for any active iteration to complete.
func (w *BackfillWorker) Stop() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
		w.wg.Wait()
	})
}

// RunOnce reads up to BatchSize new spans after doris_sync_cursor, flushes them to Doris,
// and advances doris_sync_cursor. Returns the number of spans synced.
func (w *BackfillWorker) RunOnce(ctx context.Context) (int, error) {
	cursor, err := w.source.GetDorisSyncCursor(ctx, w.cursorID)
	if err != nil {
		return 0, fmt.Errorf("doris backfill: reading cursor: %w", err)
	}
	if cursor == nil {
		cursor = &postgres.SyncCursor{}
	}

	spans, err := w.source.ReadSpansAfterCursor(ctx, *cursor, w.batch)
	if err != nil {
		return 0, fmt.Errorf("doris backfill: reading hot spans: %w", err)
	}
	if len(spans) == 0 {
		return 0, nil
	}

	if syncSender, ok := w.target.(interface {
		SendBatchSync(context.Context, []storage.Span) error
	}); ok {
		if err := syncSender.SendBatchSync(ctx, spans); err != nil {
			return 0, fmt.Errorf("doris backfill: syncing spans: %w", err)
		}
	} else {
		if err := w.target.IngestSpans(ctx, spans); err != nil {
			return 0, fmt.Errorf("doris backfill: ingesting spans: %w", err)
		}
		if err := w.target.Flush(ctx); err != nil {
			return 0, fmt.Errorf("doris backfill: flushing spans: %w", err)
		}
	}

	last := spans[len(spans)-1]
	nextCursor := postgres.SyncCursor{
		LastSyncedStartTime: last.StartTime.UTC(),
		LastSyncedSpanID:    last.SpanID,
	}
	if err := w.source.UpdateDorisSyncCursor(ctx, w.cursorID, nextCursor); err != nil {
		return 0, fmt.Errorf("doris backfill: updating cursor: %w", err)
	}

	return len(spans), nil
}
