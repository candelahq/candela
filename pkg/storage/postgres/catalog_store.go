package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/candelahq/candela/pkg/catalog"
)

// CatalogStore implements catalog.ModelCatalogStore backed by PostgreSQL.
type CatalogStore struct {
	pool *pgxpool.Pool
}

var (
	_ catalog.ModelCatalogStore     = (*CatalogStore)(nil)
	_ catalog.PolicyPreservingStore = (*CatalogStore)(nil)
)

// CatalogStore returns a catalog.ModelCatalogStore sharing this Store's pool.
func (s *Store) CatalogStore() *CatalogStore {
	return &CatalogStore{pool: s.pool}
}

// NewCatalogStore creates a CatalogStore from an existing pgxpool.Pool.
func NewCatalogStore(pool *pgxpool.Pool) *CatalogStore {
	return &CatalogStore{pool: pool}
}

func scanCatalogEntry(row pgx.Row) (catalog.Entry, error) {
	var (
		e                                    catalog.Entry
		aliasesBytes, tenantsBytes, reqBytes []byte
	)
	err := row.Scan(
		&e.Provider,
		&e.ModelID,
		&e.DisplayName,
		&e.InputPerMillion,
		&e.OutputPerMillion,
		&e.Enabled,
		&e.Category,
		&e.ContextWindow,
		&e.InputPerMillionHigh,
		&e.OutputPerMillionHigh,
		&e.TierThresholdTokens,
		&aliasesBytes,
		&tenantsBytes,
		&e.DiscountPercent,
		&e.ProviderModelID,
		&e.Region,
		&reqBytes,
		&e.UpdatedAt,
	)
	if err != nil {
		return e, err
	}
	if len(aliasesBytes) > 0 {
		_ = json.Unmarshal(aliasesBytes, &e.Aliases)
	}
	if len(tenantsBytes) > 0 {
		_ = json.Unmarshal(tenantsBytes, &e.AllowedTenants)
	}
	if len(reqBytes) > 0 {
		_ = json.Unmarshal(reqBytes, &e.RequiredAccess)
	}
	e.UpdatedAt = e.UpdatedAt.UTC()
	return e, nil
}

func marshalStringSliceJSON(s []string) string {
	if len(s) == 0 {
		return "[]"
	}
	b, err := json.Marshal(s)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func (c *CatalogStore) List(ctx context.Context, includeDisabled bool) ([]catalog.Entry, error) {
	query := `
		SELECT provider, model_id, display_name, input_per_million, output_per_million,
			enabled, category, context_window, input_per_million_high, output_per_million_high,
			tier_threshold_tokens, aliases, allowed_tenants, discount_percent,
			provider_model_id, region, required_access, updated_at
		FROM catalog_models
	`
	if !includeDisabled {
		query += ` WHERE enabled = TRUE`
	}
	query += ` ORDER BY provider ASC, model_id ASC`

	rows, err := c.pool.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("postgres catalog: listing models: %w", err)
	}
	defer rows.Close()

	entries := make([]catalog.Entry, 0)
	for rows.Next() {
		e, err := scanCatalogEntry(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres catalog: scanning model: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (c *CatalogStore) Get(ctx context.Context, provider, modelID string) (*catalog.Entry, error) {
	row := c.pool.QueryRow(ctx, `
		SELECT provider, model_id, display_name, input_per_million, output_per_million,
			enabled, category, context_window, input_per_million_high, output_per_million_high,
			tier_threshold_tokens, aliases, allowed_tenants, discount_percent,
			provider_model_id, region, required_access, updated_at
		FROM catalog_models
		WHERE provider = $1 AND model_id = $2
	`, provider, modelID)

	e, err := scanCatalogEntry(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, catalog.ErrNotFound
		}
		return nil, fmt.Errorf("postgres catalog: getting %s/%s: %w", provider, modelID, err)
	}
	return &e, nil
}

func (c *CatalogStore) Update(ctx context.Context, entry catalog.Entry) error {
	return c.UpdatePreservingPolicy(ctx, entry, false, false)
}

func (c *CatalogStore) UpdatePreservingPolicy(ctx context.Context, entry catalog.Entry, preserveAllowedTenants, preserveRequiredAccess bool) error {
	now := time.Now().UTC()
	_, err := c.pool.Exec(ctx, `
		INSERT INTO catalog_models (
			provider, model_id, display_name, input_per_million, output_per_million,
			enabled, category, context_window, input_per_million_high, output_per_million_high,
			tier_threshold_tokens, aliases, allowed_tenants, discount_percent,
			provider_model_id, region, required_access, updated_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12::jsonb, $13::jsonb, $14,
			$15, $16, $17::jsonb, $18
		)
		ON CONFLICT (provider, model_id) DO UPDATE SET
			display_name = EXCLUDED.display_name,
			input_per_million = EXCLUDED.input_per_million,
			output_per_million = EXCLUDED.output_per_million,
			enabled = EXCLUDED.enabled,
			category = EXCLUDED.category,
			context_window = EXCLUDED.context_window,
			input_per_million_high = EXCLUDED.input_per_million_high,
			output_per_million_high = EXCLUDED.output_per_million_high,
			tier_threshold_tokens = EXCLUDED.tier_threshold_tokens,
			aliases = EXCLUDED.aliases,
			allowed_tenants = CASE WHEN $19 THEN catalog_models.allowed_tenants ELSE EXCLUDED.allowed_tenants END,
			discount_percent = EXCLUDED.discount_percent,
			provider_model_id = EXCLUDED.provider_model_id,
			region = EXCLUDED.region,
			required_access = CASE WHEN $20 THEN catalog_models.required_access ELSE EXCLUDED.required_access END,
			updated_at = EXCLUDED.updated_at
	`,
		entry.Provider,
		entry.ModelID,
		entry.DisplayName,
		entry.InputPerMillion,
		entry.OutputPerMillion,
		entry.Enabled,
		entry.Category,
		entry.ContextWindow,
		entry.InputPerMillionHigh,
		entry.OutputPerMillionHigh,
		entry.TierThresholdTokens,
		marshalStringSliceJSON(entry.Aliases),
		marshalStringSliceJSON(entry.AllowedTenants),
		entry.DiscountPercent,
		entry.ProviderModelID,
		entry.Region,
		marshalStringSliceJSON(entry.RequiredAccess),
		now,
		preserveAllowedTenants,
		preserveRequiredAccess,
	)
	if err != nil {
		return fmt.Errorf("postgres catalog: updating %s/%s: %w", entry.Provider, entry.ModelID, err)
	}
	return nil
}

func (c *CatalogStore) Delete(ctx context.Context, provider, modelID string) error {
	tag, err := c.pool.Exec(ctx,
		`DELETE FROM catalog_models WHERE provider = $1 AND model_id = $2`,
		provider, modelID,
	)
	if err != nil {
		return fmt.Errorf("postgres catalog: deleting %s/%s: %w", provider, modelID, err)
	}
	if tag.RowsAffected() == 0 {
		return catalog.ErrNotFound
	}
	return nil
}

func (c *CatalogStore) Source() string { return "postgres" }
func (c *CatalogStore) Writable() bool { return true }
