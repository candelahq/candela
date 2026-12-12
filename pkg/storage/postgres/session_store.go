package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/candelahq/candela/pkg/storage"
)

var _ storage.SessionStore = (*Store)(nil)

func (s *Store) CreateSession(ctx context.Context, sess *storage.Session) error {
	if sess == nil || sess.IDHash == "" {
		return fmt.Errorf("postgres: session id_hash is required")
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = time.Now().UTC()
	}
	if sess.Role == "" {
		sess.Role = storage.RoleDeveloper
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO sessions (id_hash, user_id, email, role, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (id_hash) DO UPDATE SET
			user_id = EXCLUDED.user_id,
			email = EXCLUDED.email,
			role = EXCLUDED.role,
			expires_at = EXCLUDED.expires_at
	`, sess.IDHash, sess.UserID, normalizeID(sess.Email), sess.Role, sess.ExpiresAt.UTC(), sess.CreatedAt.UTC())
	if err != nil {
		return fmt.Errorf("postgres: creating session: %w", err)
	}
	return nil
}

func (s *Store) GetSession(ctx context.Context, idHash string) (*storage.Session, error) {
	if idHash == "" {
		return nil, storage.ErrNotFound
	}
	var sess storage.Session
	err := s.pool.QueryRow(ctx, `
		SELECT id_hash, user_id, email, role, expires_at, created_at
		FROM sessions WHERE id_hash = $1
	`, idHash).Scan(&sess.IDHash, &sess.UserID, &sess.Email, &sess.Role, &sess.ExpiresAt, &sess.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, fmt.Errorf("postgres: getting session: %w", err)
	}
	sess.ExpiresAt = sess.ExpiresAt.UTC()
	sess.CreatedAt = sess.CreatedAt.UTC()
	if !time.Now().UTC().Before(sess.ExpiresAt) {
		_ = s.DeleteSession(ctx, idHash)
		return nil, storage.ErrNotFound
	}
	return &sess, nil
}

func (s *Store) DeleteSession(ctx context.Context, idHash string) error {
	if idHash == "" {
		return nil
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE id_hash = $1`, idHash); err != nil {
		return fmt.Errorf("postgres: deleting session: %w", err)
	}
	return nil
}

func (s *Store) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= $1`, time.Now().UTC())
	if err != nil {
		return 0, fmt.Errorf("postgres: deleting expired sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}
