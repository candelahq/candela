package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/candelahq/candela/pkg/storage"
)

var _ storage.ProjectStore = (*Store)(nil)

func generateHexID(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("postgres: generating ID: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func (s *Store) CreateProject(ctx context.Context, p storage.Project) (*storage.Project, error) {
	if p.ID == "" {
		id, err := generateHexID(12)
		if err != nil {
			return nil, err
		}
		p.ID = id
	}
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now

	_, err := s.pool.Exec(ctx, `
		INSERT INTO projects (id, name, description, environment, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, p.ID, p.Name, p.Description, p.Environment, p.CreatedAt, p.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("postgres: project %q: %w", p.ID, storage.ErrAlreadyExists)
		}
		return nil, fmt.Errorf("postgres: create project: %w", err)
	}
	return &p, nil
}

func (s *Store) GetProject(ctx context.Context, id string) (*storage.Project, error) {
	var p storage.Project
	err := s.pool.QueryRow(ctx, `
		SELECT id, name, description, environment, created_at, updated_at
		FROM projects WHERE id = $1
	`, id).Scan(&p.ID, &p.Name, &p.Description, &p.Environment, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("postgres: project %q: %w", id, storage.ErrNotFound)
		}
		return nil, fmt.Errorf("postgres: get project: %w", err)
	}
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()
	return &p, nil
}

func (s *Store) ListProjects(ctx context.Context, limit, offset int) ([]storage.Project, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	var total int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM projects`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("postgres: count projects: %w", err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id, name, description, environment, created_at, updated_at
		FROM projects ORDER BY created_at DESC LIMIT $1 OFFSET $2
	`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("postgres: list projects: %w", err)
	}
	defer rows.Close()

	var projects []storage.Project
	for rows.Next() {
		var p storage.Project
		if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.Environment, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("postgres: scan project: %w", err)
		}
		p.CreatedAt = p.CreatedAt.UTC()
		p.UpdatedAt = p.UpdatedAt.UTC()
		projects = append(projects, p)
	}
	return projects, total, rows.Err()
}

func (s *Store) UpdateProject(ctx context.Context, p storage.Project) (*storage.Project, error) {
	p.UpdatedAt = time.Now().UTC()
	tag, err := s.pool.Exec(ctx, `
		UPDATE projects SET name = $1, description = $2, environment = $3, updated_at = $4
		WHERE id = $5
	`, p.Name, p.Description, p.Environment, p.UpdatedAt, p.ID)
	if err != nil {
		return nil, fmt.Errorf("postgres: update project: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fmt.Errorf("postgres: project %q: %w", p.ID, storage.ErrNotFound)
	}
	return s.GetProject(ctx, p.ID)
}

func (s *Store) DeleteProject(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("postgres: delete project: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: project %q: %w", id, storage.ErrNotFound)
	}
	return nil
}

func (s *Store) CreateAPIKey(ctx context.Context, key storage.APIKey, fullKey string) (*storage.APIKey, error) {
	if len(fullKey) < 8 {
		return nil, fmt.Errorf("postgres: fullKey must be at least 8 chars")
	}
	if key.ID == "" {
		id, err := generateHexID(12)
		if err != nil {
			return nil, err
		}
		key.ID = id
	}
	key.CreatedAt = time.Now().UTC()
	key.Active = true

	hash, err := bcrypt.GenerateFromPassword([]byte(fullKey), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("postgres: hash api key: %w", err)
	}
	key.KeyHash = string(hash)
	key.KeyPrefix = fullKey[:8]

	var expiresPtr *time.Time
	if !key.ExpiresAt.IsZero() {
		t := key.ExpiresAt.UTC()
		expiresPtr = &t
	}

	_, err = s.pool.Exec(ctx, `
		INSERT INTO api_keys (id, project_id, name, key_hash, key_prefix, active, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, TRUE, $6, $7)
	`, key.ID, key.ProjectID, key.Name, key.KeyHash, key.KeyPrefix, key.CreatedAt, expiresPtr)
	if err != nil {
		return nil, fmt.Errorf("postgres: create api key: %w", err)
	}
	return &key, nil
}

func (s *Store) ListAPIKeys(ctx context.Context, projectID string) ([]storage.APIKey, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, name, key_prefix, active, created_at, expires_at
		FROM api_keys WHERE project_id = $1 ORDER BY created_at DESC
	`, projectID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list api keys: %w", err)
	}
	defer rows.Close()

	var keys []storage.APIKey
	for rows.Next() {
		var k storage.APIKey
		var expiresAt *time.Time
		if err := rows.Scan(&k.ID, &k.ProjectID, &k.Name, &k.KeyPrefix, &k.Active, &k.CreatedAt, &expiresAt); err != nil {
			return nil, fmt.Errorf("postgres: scan api key: %w", err)
		}
		k.CreatedAt = k.CreatedAt.UTC()
		if expiresAt != nil {
			k.ExpiresAt = expiresAt.UTC()
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

func (s *Store) RevokeAPIKey(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE api_keys SET active = FALSE WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("postgres: revoke api key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: api key %q: %w", id, storage.ErrNotFound)
	}
	return nil
}

func (s *Store) ValidateAPIKey(ctx context.Context, rawKey string) (*storage.APIKey, error) {
	if len(rawKey) < 8 {
		return nil, fmt.Errorf("postgres: invalid key format")
	}
	prefix := rawKey[:8]

	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, name, key_hash, key_prefix, active, created_at, expires_at
		FROM api_keys WHERE key_prefix = $1 AND active = TRUE
	`, prefix)
	if err != nil {
		return nil, fmt.Errorf("postgres: validate key: %w", err)
	}
	defer rows.Close()

	now := time.Now().UTC()
	for rows.Next() {
		var k storage.APIKey
		var expiresAt *time.Time
		if err := rows.Scan(&k.ID, &k.ProjectID, &k.Name, &k.KeyHash, &k.KeyPrefix, &k.Active, &k.CreatedAt, &expiresAt); err != nil {
			continue
		}
		k.CreatedAt = k.CreatedAt.UTC()
		if expiresAt != nil {
			k.ExpiresAt = expiresAt.UTC()
			if now.After(k.ExpiresAt) {
				continue
			}
		}
		if err := bcrypt.CompareHashAndPassword([]byte(k.KeyHash), []byte(rawKey)); err == nil {
			return &k, nil
		}
	}
	return nil, fmt.Errorf("postgres: invalid api key")
}
