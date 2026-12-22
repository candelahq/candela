package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/candelahq/candela/pkg/storage"
)

var _ storage.CLITokenStore = (*Store)(nil)

func (s *Store) CreateCLIToken(ctx context.Context, tok *storage.CLIToken) error {
	if tok == nil || tok.ID == "" || tok.TokenHash == "" {
		return fmt.Errorf("postgres: cli token id and token_hash are required")
	}
	if tok.UserID == "" {
		return fmt.Errorf("postgres: cli token user_id is required")
	}
	if tok.CreatedAt.IsZero() {
		tok.CreatedAt = time.Now().UTC()
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO cli_tokens (id, token_hash, token_prefix, user_id, email, name, created_at, last_used_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`, tok.ID, tok.TokenHash, tok.TokenPrefix, tok.UserID, normalizeID(tok.Email), tok.Name, tok.CreatedAt.UTC(), tok.LastUsedAt, tok.ExpiresAt.UTC())
	if err != nil {
		return fmt.Errorf("postgres: creating cli token: %w", err)
	}
	return nil
}

func (s *Store) GetCLIToken(ctx context.Context, tokenHash string) (*storage.CLIToken, error) {
	if tokenHash == "" {
		return nil, storage.ErrNotFound
	}
	var tok storage.CLIToken
	err := s.pool.QueryRow(ctx, `
		SELECT id, token_hash, token_prefix, user_id, email, name, created_at, last_used_at, expires_at
		FROM cli_tokens WHERE token_hash = $1
	`, tokenHash).Scan(
		&tok.ID, &tok.TokenHash, &tok.TokenPrefix, &tok.UserID, &tok.Email, &tok.Name,
		&tok.CreatedAt, &tok.LastUsedAt, &tok.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, fmt.Errorf("postgres: getting cli token: %w", err)
	}
	tok.CreatedAt = tok.CreatedAt.UTC()
	tok.ExpiresAt = tok.ExpiresAt.UTC()
	if tok.LastUsedAt != nil {
		t := tok.LastUsedAt.UTC()
		tok.LastUsedAt = &t
	}
	if !time.Now().UTC().Before(tok.ExpiresAt) {
		_ = s.DeleteCLIToken(ctx, tok.ID)
		return nil, storage.ErrNotFound
	}
	return &tok, nil
}

func (s *Store) GetCLITokenByID(ctx context.Context, id string) (*storage.CLIToken, error) {
	if id == "" {
		return nil, storage.ErrNotFound
	}
	var tok storage.CLIToken
	err := s.pool.QueryRow(ctx, `
		SELECT id, token_hash, token_prefix, user_id, email, name, created_at, last_used_at, expires_at
		FROM cli_tokens WHERE id = $1
	`, id).Scan(
		&tok.ID, &tok.TokenHash, &tok.TokenPrefix, &tok.UserID, &tok.Email, &tok.Name,
		&tok.CreatedAt, &tok.LastUsedAt, &tok.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, fmt.Errorf("postgres: getting cli token by id: %w", err)
	}
	tok.CreatedAt = tok.CreatedAt.UTC()
	tok.ExpiresAt = tok.ExpiresAt.UTC()
	if tok.LastUsedAt != nil {
		t := tok.LastUsedAt.UTC()
		tok.LastUsedAt = &t
	}
	return &tok, nil
}

func (s *Store) ListCLITokens(ctx context.Context, userID string) ([]*storage.CLIToken, error) {
	if userID == "" {
		return nil, fmt.Errorf("postgres: user_id is required to list cli tokens")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, token_hash, token_prefix, user_id, email, name, created_at, last_used_at, expires_at
		FROM cli_tokens
		WHERE user_id = $1 AND expires_at > $2
		ORDER BY created_at DESC
	`, userID, time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("postgres: listing cli tokens: %w", err)
	}
	defer rows.Close()

	var tokens []*storage.CLIToken
	for rows.Next() {
		var tok storage.CLIToken
		if err := rows.Scan(
			&tok.ID, &tok.TokenHash, &tok.TokenPrefix, &tok.UserID, &tok.Email, &tok.Name,
			&tok.CreatedAt, &tok.LastUsedAt, &tok.ExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("postgres: scanning cli token: %w", err)
		}
		tok.CreatedAt = tok.CreatedAt.UTC()
		tok.ExpiresAt = tok.ExpiresAt.UTC()
		if tok.LastUsedAt != nil {
			t := tok.LastUsedAt.UTC()
			tok.LastUsedAt = &t
		}
		tokens = append(tokens, &tok)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: iterating cli tokens: %w", err)
	}
	return tokens, nil
}

func (s *Store) TouchCLITokenLastUsed(ctx context.Context, tokenHash string, at time.Time) error {
	if tokenHash == "" {
		return nil
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE cli_tokens SET last_used_at = $2 WHERE token_hash = $1
	`, tokenHash, at.UTC()); err != nil {
		return fmt.Errorf("postgres: updating cli token last_used_at: %w", err)
	}
	return nil
}

func (s *Store) DeleteCLIToken(ctx context.Context, id string) error {
	if id == "" {
		return storage.ErrNotFound
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM cli_tokens WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("postgres: deleting cli token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return storage.ErrNotFound
	}
	return nil
}

func (s *Store) DeleteExpiredCLITokens(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM cli_tokens WHERE expires_at <= $1`, time.Now().UTC())
	if err != nil {
		return 0, fmt.Errorf("postgres: deleting expired cli tokens: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (s *Store) CreateCLIAuthCode(ctx context.Context, code *storage.CLIAuthCode) error {
	if code == nil || code.CodeHash == "" {
		return fmt.Errorf("postgres: cli auth code hash is required")
	}
	if code.CreatedAt.IsZero() {
		code.CreatedAt = time.Now().UTC()
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO cli_auth_codes (code_hash, user_id, email, name, redirect_uri, code_challenge, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, code.CodeHash, code.UserID, normalizeID(code.Email), code.Name, code.RedirectURI, code.CodeChallenge, code.ExpiresAt.UTC(), code.CreatedAt.UTC())
	if err != nil {
		return fmt.Errorf("postgres: creating cli auth code: %w", err)
	}
	return nil
}

func (s *Store) ConsumeCLIAuthCode(ctx context.Context, codeHash string) (*storage.CLIAuthCode, error) {
	if codeHash == "" {
		return nil, storage.ErrNotFound
	}
	var rec storage.CLIAuthCode
	err := s.pool.QueryRow(ctx, `
		DELETE FROM cli_auth_codes
		WHERE code_hash = $1
		RETURNING code_hash, user_id, email, name, redirect_uri, code_challenge, expires_at, created_at
	`, codeHash).Scan(
		&rec.CodeHash, &rec.UserID, &rec.Email, &rec.Name,
		&rec.RedirectURI, &rec.CodeChallenge, &rec.ExpiresAt, &rec.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, fmt.Errorf("postgres: consuming cli auth code: %w", err)
	}
	rec.ExpiresAt = rec.ExpiresAt.UTC()
	rec.CreatedAt = rec.CreatedAt.UTC()
	if !time.Now().UTC().Before(rec.ExpiresAt) {
		return nil, storage.ErrNotFound
	}
	return &rec, nil
}

func (s *Store) DeleteExpiredCLIAuthCodes(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM cli_auth_codes WHERE expires_at <= $1`, time.Now().UTC())
	if err != nil {
		return 0, fmt.Errorf("postgres: deleting expired cli auth codes: %w", err)
	}
	return tag.RowsAffected(), nil
}
