package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/candelahq/candela/pkg/storage"
)

// SpendOutbox implements storage.SpendOutbox backed by PostgreSQL.
type SpendOutbox struct {
	pool *pgxpool.Pool
}

var _ storage.SpendOutbox = (*SpendOutbox)(nil)

// SpendOutbox returns a storage.SpendOutbox sharing this Store's pool.
func (s *Store) SpendOutbox() *SpendOutbox {
	return &SpendOutbox{pool: s.pool}
}

func (o *SpendOutbox) Enqueue(ctx context.Context, rec storage.SpendRecord) error {
	if rec.ID == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return fmt.Errorf("postgres spend_outbox: generating id: %w", err)
		}
		rec.ID = hex.EncodeToString(b)
	}
	if rec.CostUSD < 0 {
		return fmt.Errorf("postgres spend_outbox: rejecting negative cost: %f", rec.CostUSD)
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	created := rec.CreatedAt.UTC()

	_, err := o.pool.Exec(ctx, `
		INSERT INTO spend_outbox (id, user_id, task_id, cost_usd, tokens, attempt_count, created_at, next_retry_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
	`, rec.ID, rec.UserID, rec.TaskID, rec.CostUSD, rec.Tokens, rec.AttemptCount, created)
	if err != nil {
		return fmt.Errorf("postgres spend_outbox: enqueue: %w", err)
	}
	return nil
}

func (o *SpendOutbox) Peek(ctx context.Context, limit int) ([]storage.SpendRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := o.pool.Query(ctx, `
		SELECT id, user_id, task_id, cost_usd, tokens, attempt_count, created_at
		FROM spend_outbox
		WHERE next_retry_at <= $1
		ORDER BY created_at ASC
		LIMIT $2
	`, time.Now().UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("postgres spend_outbox: peek: %w", err)
	}
	defer rows.Close()

	var records []storage.SpendRecord
	for rows.Next() {
		var rec storage.SpendRecord
		if err := rows.Scan(&rec.ID, &rec.UserID, &rec.TaskID, &rec.CostUSD, &rec.Tokens, &rec.AttemptCount, &rec.CreatedAt); err != nil {
			return nil, fmt.Errorf("postgres spend_outbox: scan: %w", err)
		}
		rec.CreatedAt = rec.CreatedAt.UTC()
		if rec.CostUSD < 0 || rec.CostUSD > 1000 {
			slog.Error("postgres spend_outbox: rejecting anomalous cost record",
				"id", rec.ID, "user_id", rec.UserID, "cost_usd", rec.CostUSD)
			continue
		}
		records = append(records, rec)
	}
	return records, rows.Err()
}

func (o *SpendOutbox) Delete(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := o.pool.Exec(ctx, `DELETE FROM spend_outbox WHERE id = ANY($1)`, ids); err != nil {
		return fmt.Errorf("postgres spend_outbox: delete: %w", err)
	}
	return nil
}

func (o *SpendOutbox) IncrementAttempt(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := o.pool.Exec(ctx, `
		UPDATE spend_outbox
		SET attempt_count = attempt_count + 1, next_retry_at = $1
		WHERE id = ANY($2)
	`, time.Now().UTC(), ids); err != nil {
		return fmt.Errorf("postgres spend_outbox: increment attempt: %w", err)
	}
	return nil
}

func backoffDelay(attempt int) time.Duration {
	delay := 10 * time.Second
	for i := 0; i < attempt && i < 10; i++ {
		delay *= 2
	}
	if delay > time.Hour {
		delay = time.Hour
	}
	return delay
}

func (o *SpendOutbox) RetryLater(ctx context.Context, id string, currentAttempt int) error {
	nextRetry := time.Now().UTC().Add(backoffDelay(currentAttempt))
	_, err := o.pool.Exec(ctx, `
		UPDATE spend_outbox
		SET attempt_count = attempt_count + 1, next_retry_at = $1
		WHERE id = $2
	`, nextRetry, id)
	return err
}

func (o *SpendOutbox) Pending(ctx context.Context) (int64, error) {
	var count int64
	if err := o.pool.QueryRow(ctx, `SELECT COUNT(*) FROM spend_outbox`).Scan(&count); err != nil {
		return 0, fmt.Errorf("postgres spend_outbox: pending: %w", err)
	}
	return count, nil
}

// Close is a no-op because SpendOutbox shares Store's pgxpool.Pool.
func (o *SpendOutbox) Close() error {
	return nil
}
