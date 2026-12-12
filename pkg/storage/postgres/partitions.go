package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const spanPartitionLockKey = "candela_span_partitions"

var spanPartitionNameRe = regexp.MustCompile(`^spans_(\d{4})_(\d{2})_(\d{2})$`)

// partitionNameForDate returns the daily partition table name for the UTC date of t.
func partitionNameForDate(t time.Time) string {
	u := t.UTC()
	return fmt.Sprintf("spans_%04d_%02d_%02d", u.Year(), u.Month(), u.Day())
}

// partitionBoundsForDate returns the inclusive start and exclusive end UTC timestamps for the day of t.
func partitionBoundsForDate(t time.Time) (time.Time, time.Time) {
	u := t.UTC()
	start := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 0, 1)
}

// parsePartitionDate parses a partition table name spans_YYYY_MM_DD back into its UTC date.
func parsePartitionDate(name string) (time.Time, bool) {
	m := spanPartitionNameRe.FindStringSubmatch(name)
	if len(m) != 4 {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", m[1]+"-"+m[2]+"-"+m[3])
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func createPartitionOnConn(ctx context.Context, conn *pgxpool.Conn, day time.Time) error {
	name := partitionNameForDate(day)
	start, end := partitionBoundsForDate(day)

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin partition tx %s: %w", name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, name); err != nil {
		return fmt.Errorf("acquiring partition lock %s: %w", name, err)
	}

	ddl := fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s PARTITION OF spans FOR VALUES FROM ('%s') TO ('%s')`,
		quoteIdent(name),
		start.Format(time.RFC3339),
		end.Format(time.RFC3339),
	)
	if _, err := tx.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("creating partition %s: %w", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing partition %s: %w", name, err)
	}
	return nil
}

func shouldDropPartition(partDate, cutoff time.Time, requireDorisSync bool, syncedCursor *time.Time) bool {
	if !partDate.Before(cutoff) {
		return false
	}
	if !requireDorisSync {
		return true
	}
	if syncedCursor == nil {
		return false
	}
	_, partEnd := partitionBoundsForDate(partDate)
	return !partEnd.After(syncedCursor.UTC())
}

// EnsurePartitions creates daily partitions from today through +3 days ahead and drops
// partitions older than RetentionDays. Acquires pg_try_advisory_lock(hashtext('candela_span_partitions'))
// so only one replica performs maintenance at a time.
func (s *Store) EnsurePartitions(ctx context.Context, now time.Time) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquiring partition conn: %w", err)
	}
	defer conn.Release()

	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, spanPartitionLockKey).Scan(&locked); err != nil {
		return fmt.Errorf("acquiring partition advisory lock: %w", err)
	}
	if !locked {
		slog.Debug("postgres: partition maintenance lock held by another replica, skipping")
		return nil
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtext($1))`, spanPartitionLockKey)
	}()

	nowUTC := now.UTC()
	today := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)

	// Pre-create today through +3 days ahead.
	for d := 0; d <= defaultPartitionAhead; d++ {
		day := today.AddDate(0, 0, d)
		if err := createPartitionOnConn(ctx, conn, day); err != nil {
			return err
		}
	}

	// Drop partitions strictly older than RetentionDays. When RequireDorisSyncBeforeDrop
	// is enabled (tiered storage mode), retain any partition whose end-of-day has not
	// yet been passed by doris_sync_cursor.
	cutoff := today.AddDate(0, 0, -s.retentionDays)
	var syncedCursor *time.Time
	if s.requireDorisSyncBeforeDrop {
		if err := conn.QueryRow(ctx, `SELECT MIN(last_synced_start_time) FROM doris_sync_cursor`).Scan(&syncedCursor); err != nil {
			return fmt.Errorf("querying doris_sync_cursor: %w", err)
		}
	}

	rows, err := conn.Query(ctx, `
		SELECT c.relname
		FROM pg_inherits i
		JOIN pg_class parent ON parent.oid = i.inhparent
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE parent.relname = 'spans'
			AND n.nspname = current_schema()
	`)
	if err != nil {
		return fmt.Errorf("listing span partitions: %w", err)
	}
	var existing []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil {
			existing = append(existing, name)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterating span partitions: %w", err)
	}
	rows.Close()

	for _, name := range existing {
		partDate, ok := parsePartitionDate(name)
		if !ok {
			continue
		}
		if shouldDropPartition(partDate, cutoff, s.requireDorisSyncBeforeDrop, syncedCursor) {
			dropSQL := fmt.Sprintf(`DROP TABLE IF EXISTS %s`, quoteIdent(name))
			if _, err := conn.Exec(ctx, dropSQL); err != nil {
				return fmt.Errorf("dropping expired partition %s: %w", name, err)
			}
			slog.Info("postgres: dropped expired span partition", "partition", name, "cutoff", cutoff.Format("2006-01-02"))
		} else if partDate.Before(cutoff) && s.requireDorisSyncBeforeDrop {
			cursorStr := "<none>"
			if syncedCursor != nil {
				cursorStr = syncedCursor.UTC().Format(time.RFC3339)
			}
			slog.Warn("postgres: retaining expired partition not yet synced to doris",
				"partition", name, "synced_cursor", cursorStr)
		}
	}

	return nil
}

// ensurePartitionForDates ensures daily partitions exist for a set of UTC dates (e.g., before CopyFrom).
func (s *Store) ensurePartitionForDates(ctx context.Context, dates []time.Time) error {
	if len(dates) == 0 {
		return nil
	}
	seen := make(map[string]time.Time, len(dates))
	for _, t := range dates {
		name := partitionNameForDate(t)
		if _, ok := seen[name]; !ok {
			seen[name] = t
		}
	}

	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquiring conn for span partitions: %w", err)
	}
	defer conn.Release()

	for _, day := range seen {
		if err := createPartitionOnConn(ctx, conn, day); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) startPartitionMaintainer() {
	s.partMu.Lock()
	defer s.partMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	s.partCancel = cancel
	s.partWG.Add(1)

	go func() {
		defer s.partWG.Done()
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runCtx, runCancel := context.WithTimeout(ctx, 30*time.Second)
				if err := s.EnsurePartitions(runCtx, time.Now().UTC()); err != nil {
					slog.Warn("postgres: hourly partition maintenance failed", "error", err)
				}
				runCancel()
			}
		}
	}()
}
