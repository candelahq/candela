package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/candelahq/candela/pkg/billing"
	"github.com/candelahq/candela/pkg/storage"
)

const defaultRateLimit = 60 // requests per minute

var _ storage.UserStore = (*Store)(nil)

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func currentPeriodKey(periodType string, loc *time.Location, now time.Time) string {
	if loc == nil {
		loc = time.UTC
	}
	now = now.In(loc)
	switch periodType {
	case "monthly":
		return now.Format("2006-01")
	case "weekly":
		year, week := now.ISOWeek()
		return fmt.Sprintf("%d-W%02d", year, week)
	default:
		return now.Format("2006-01-02")
	}
}

func scanUserRow(row pgx.Row) (*storage.UserRecord, error) {
	var (
		u            storage.UserRecord
		displayName  *string
		rateLimit    *int32
		tagsBytes    []byte
		lastSeenAt   *time.Time
		lastActiveAt *time.Time
	)
	err := row.Scan(
		&u.ID,
		&u.Email,
		&displayName,
		&u.Role,
		&u.Status,
		&tagsBytes,
		&rateLimit,
		&u.CreatedAt,
		&lastSeenAt,
		&lastActiveAt,
	)
	if err != nil {
		return nil, err
	}
	u.DisplayName = displayName
	if rateLimit != nil {
		rl := int(*rateLimit)
		u.RateLimit = &rl
	}
	if lastSeenAt != nil {
		u.LastSeenAt = lastSeenAt.UTC()
	}
	if lastActiveAt != nil {
		u.LastActiveAt = lastActiveAt.UTC()
	}
	u.CreatedAt = u.CreatedAt.UTC()
	if len(tagsBytes) > 0 {
		_ = json.Unmarshal(tagsBytes, &u.AccessTags)
	}
	if u.AccessTags == nil {
		u.AccessTags = []string{}
	}
	return &u, nil
}

// ──────────────────────────────────────────
// User CRUD
// ──────────────────────────────────────────

func (s *Store) CreateUser(ctx context.Context, user *storage.UserRecord) error {
	if user == nil || strings.TrimSpace(user.Email) == "" {
		return fmt.Errorf("postgres: email is required for user creation")
	}

	user.Email = normalizeID(user.Email)
	if user.ID == "" {
		user.ID = user.Email
	} else {
		user.ID = normalizeID(user.ID)
	}
	if user.CreatedAt.IsZero() {
		user.CreatedAt = time.Now().UTC()
	}
	if user.Status == "" {
		user.Status = storage.StatusProvisioned
	}
	if user.Role == "" {
		user.Role = storage.RoleDeveloper
	}

	tagsJSON, err := json.Marshal(user.AccessTags)
	if err != nil || len(tagsJSON) == 0 || string(tagsJSON) == "null" {
		tagsJSON = []byte("[]")
	}

	var seenPtr, activePtr *time.Time
	if !user.LastSeenAt.IsZero() {
		t := user.LastSeenAt.UTC()
		seenPtr = &t
	}
	if !user.LastActiveAt.IsZero() {
		t := user.LastActiveAt.UTC()
		activePtr = &t
	}

	_, err = s.pool.Exec(ctx, `
		INSERT INTO users (
			id, email, display_name, role, status, access_tags, rate_limit, created_at, last_seen_at, last_active_at
		) VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9, $10)
	`,
		user.ID,
		user.Email,
		user.DisplayName,
		user.Role,
		user.Status,
		string(tagsJSON),
		user.RateLimit,
		user.CreatedAt.UTC(),
		seenPtr,
		activePtr,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("postgres: %w: user %s", storage.ErrAlreadyExists, user.ID)
		}
		return fmt.Errorf("postgres: creating user: %w", err)
	}

	s.userCache.invalidate(user.ID, user.Email)
	return nil
}

func (s *Store) GetUser(ctx context.Context, id string) (*storage.UserRecord, error) {
	norm := normalizeID(id)
	if norm == "" {
		return nil, fmt.Errorf("postgres: user %q: %w", id, storage.ErrNotFound)
	}

	if cached, ok := s.userCache.get(norm); ok {
		return cached, nil
	}
	gen := s.userCache.generation()

	row := s.pool.QueryRow(ctx, `
		SELECT id, email, display_name, role, status, access_tags, rate_limit, created_at, last_seen_at, last_active_at
		FROM users WHERE id = $1 OR email = $1
		LIMIT 1
	`, norm)

	u, err := scanUserRow(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("postgres: user %s: %w", id, storage.ErrNotFound)
		}
		return nil, fmt.Errorf("postgres: getting user: %w", err)
	}

	s.userCache.setIfGen(u, gen)
	return cloneUserRecord(u), nil
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (*storage.UserRecord, error) {
	return s.GetUser(ctx, email)
}

func (s *Store) GetUsers(ctx context.Context, ids []string) (map[string]*storage.UserRecord, error) {
	res := make(map[string]*storage.UserRecord, len(ids))
	if len(ids) == 0 {
		return res, nil
	}

	normIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if n := normalizeID(id); n != "" {
			normIDs = append(normIDs, n)
		}
	}
	if len(normIDs) == 0 {
		return res, nil
	}

	gen := s.userCache.generation()
	rows, err := s.pool.Query(ctx, `
		SELECT id, email, display_name, role, status, access_tags, rate_limit, created_at, last_seen_at, last_active_at
		FROM users WHERE id = ANY($1)
	`, normIDs)
	if err != nil {
		return nil, fmt.Errorf("postgres: batch fetching users: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		u, err := scanUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres: scanning user: %w", err)
		}
		res[u.ID] = u
		s.userCache.setIfGen(u, gen)
	}
	return res, rows.Err()
}

func (s *Store) ListUsers(ctx context.Context, statusFilter string, limit, offset int) ([]*storage.UserRecord, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	var total int
	var rows pgx.Rows
	var err error
	if statusFilter != "" {
		if err = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE status = $1`, statusFilter).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("postgres: counting users: %w", err)
		}
		rows, err = s.pool.Query(ctx, `
			SELECT id, email, display_name, role, status, access_tags, rate_limit, created_at, last_seen_at, last_active_at
			FROM users WHERE status = $1 ORDER BY id ASC LIMIT $2 OFFSET $3
		`, statusFilter, limit, offset)
	} else {
		if err = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM users`).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("postgres: counting users: %w", err)
		}
		rows, err = s.pool.Query(ctx, `
			SELECT id, email, display_name, role, status, access_tags, rate_limit, created_at, last_seen_at, last_active_at
			FROM users ORDER BY id ASC LIMIT $1 OFFSET $2
		`, limit, offset)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("postgres: listing users: %w", err)
	}
	defer rows.Close()

	users := make([]*storage.UserRecord, 0)
	for rows.Next() {
		u, err := scanUserRow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("postgres: scanning user: %w", err)
		}
		users = append(users, u)
	}
	return users, total, rows.Err()
}

func (s *Store) UpdateUser(ctx context.Context, user *storage.UserRecord) error {
	if user == nil || user.ID == "" {
		return fmt.Errorf("postgres: user ID is required for update")
	}

	id := normalizeID(user.ID)
	var sets []string
	var args []any
	argIdx := 1

	if user.DisplayName != nil {
		sets = append(sets, fmt.Sprintf("display_name = $%d", argIdx))
		args = append(args, *user.DisplayName)
		argIdx++
	}
	if user.Role != "" {
		sets = append(sets, fmt.Sprintf("role = $%d", argIdx))
		args = append(args, user.Role)
		argIdx++
	}
	if user.Status != "" {
		sets = append(sets, fmt.Sprintf("status = $%d", argIdx))
		args = append(args, user.Status)
		argIdx++
	}
	if user.RateLimit != nil {
		sets = append(sets, fmt.Sprintf("rate_limit = $%d", argIdx))
		args = append(args, *user.RateLimit)
		argIdx++
	}
	if !user.LastSeenAt.IsZero() {
		sets = append(sets, fmt.Sprintf("last_seen_at = $%d", argIdx))
		args = append(args, user.LastSeenAt.UTC())
		argIdx++
	}
	if user.AccessTags != nil {
		tagsJSON, _ := json.Marshal(user.AccessTags)
		sets = append(sets, fmt.Sprintf("access_tags = $%d::jsonb", argIdx))
		args = append(args, string(tagsJSON))
		argIdx++
	}

	if len(sets) == 0 {
		return nil
	}

	args = append(args, id)
	query := fmt.Sprintf("UPDATE users SET %s WHERE id = $%d RETURNING email", strings.Join(sets, ", "), argIdx)
	var email string
	err := s.pool.QueryRow(ctx, query, args...).Scan(&email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("postgres: user %s: %w", id, storage.ErrNotFound)
		}
		return fmt.Errorf("postgres: updating user: %w", err)
	}

	s.userCache.invalidate(id, email, user.Email)
	return nil
}

func (s *Store) TouchLastSeen(ctx context.Context, id string) error {
	id = normalizeID(id)
	var email string
	err := s.pool.QueryRow(ctx, `
		UPDATE users
		SET last_seen_at = $1,
			status = CASE WHEN status = 'provisioned' THEN 'active' ELSE status END
		WHERE (id = $2 OR email = $2) AND status IN ('active', 'provisioned')
		RETURNING email
	`, time.Now().UTC(), id).Scan(&email)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("postgres: touching last_seen: %w", err)
	}
	s.userCache.invalidate(id, email)
	return nil
}

func (s *Store) TouchLastActive(ctx context.Context, id string) error {
	id = normalizeID(id)
	var email string
	err := s.pool.QueryRow(ctx, `
		UPDATE users SET last_active_at = $1
		WHERE id = $2 OR email = $2
		RETURNING email
	`, time.Now().UTC(), id).Scan(&email)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("postgres: touching last_active: %w", err)
	}
	s.userCache.invalidate(id, email)
	return nil
}

func (s *Store) DeleteUser(ctx context.Context, id string) error {
	id = normalizeID(id)
	var email string
	err := s.pool.QueryRow(ctx, `DELETE FROM users WHERE id = $1 RETURNING email`, id).Scan(&email)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("postgres: deleting user: %w", err)
	}
	s.userCache.invalidate(id, email)
	return nil
}

// ensureUserExists inserts a minimal active user row if none exists, so foreign-keyed
// sub-tables (budgets, grants, model_limits, audit_logs) work for auto-provisioned SAs.
func ensureUserExistsTx(ctx context.Context, tx pgx.Tx, userID string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO users (id, email, role, status, created_at)
		VALUES ($1, $1, 'developer', 'active', $2)
		ON CONFLICT DO NOTHING
	`, userID, time.Now().UTC())
	return err
}

// ──────────────────────────────────────────
// Budgets
// ──────────────────────────────────────────

func (s *Store) SetBudget(ctx context.Context, budget *storage.BudgetRecord) error {
	if budget == nil || budget.UserID == "" {
		return fmt.Errorf("postgres: user_id is required for budget")
	}

	userID := normalizeID(budget.UserID)
	if budget.PeriodType == "" {
		budget.PeriodType = "daily"
	}

	now := time.Now().UTC()
	loc := s.getLocation()
	periodKey := currentPeriodKey(budget.PeriodType, loc, now)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("postgres: begin set budget tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := ensureUserExistsTx(ctx, tx, userID); err != nil {
		return fmt.Errorf("postgres: ensuring user for budget: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO budgets (user_id, limit_usd, period_type, soft_blocked, updated_at)
		VALUES ($1, $2, $3, FALSE, $4)
		ON CONFLICT (user_id) DO UPDATE SET
			limit_usd = EXCLUDED.limit_usd,
			period_type = EXCLUDED.period_type,
			updated_at = EXCLUDED.updated_at
	`, userID, budget.LimitUSD, budget.PeriodType, now); err != nil {
		return fmt.Errorf("postgres: saving budget config: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO daily_spend (
			user_id, period_key, limit_usd, spent_usd, tokens_used, all_tokens_used, period_type, updated_at
		) VALUES ($1, $2, $3, 0, 0, 0, $4, $5)
		ON CONFLICT (user_id, period_key) DO UPDATE SET
			limit_usd = EXCLUDED.limit_usd,
			updated_at = EXCLUDED.updated_at
	`, userID, periodKey, budget.LimitUSD, budget.PeriodType, now); err != nil {
		return fmt.Errorf("postgres: saving daily spend row: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit set budget: %w", err)
	}

	s.userCache.invalidate(userID)
	return nil
}

func (s *Store) GetBudget(ctx context.Context, userID string) (*storage.BudgetRecord, error) {
	userID = normalizeID(userID)
	loc := s.getLocation()
	now := time.Now().In(loc)

	var (
		limitUSD   float64
		periodType string
	)
	err := s.pool.QueryRow(ctx,
		`SELECT limit_usd, period_type FROM budgets WHERE user_id = $1`,
		userID,
	).Scan(&limitUSD, &periodType)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("postgres: getting budget config: %w", err)
	}
	if periodType == "" {
		periodType = "daily"
	}
	periodKey := currentPeriodKey(periodType, loc, now)

	var (
		b            storage.BudgetRecord
		pStart, pEnd *time.Time
	)
	spendErr := s.pool.QueryRow(ctx, `
		SELECT limit_usd, spent_usd, tokens_used, all_tokens_used, period_start, period_end
		FROM daily_spend WHERE user_id = $1 AND period_key = $2
	`, userID, periodKey).Scan(&b.LimitUSD, &b.SpentUSD, &b.TokensUsed, &b.AllTokensUsed, &pStart, &pEnd)
	if spendErr != nil {
		if errors.Is(spendErr, pgx.ErrNoRows) {
			return &storage.BudgetRecord{
				UserID:     userID,
				LimitUSD:   limitUSD,
				SpentUSD:   0,
				TokensUsed: 0,
				PeriodType: periodType,
				PeriodKey:  periodKey,
			}, nil
		}
		return nil, fmt.Errorf("postgres: getting daily spend: %w", spendErr)
	}

	b.UserID = userID
	b.PeriodType = periodType
	b.PeriodKey = periodKey
	if pStart != nil {
		b.PeriodStart = pStart.UTC()
	}
	if pEnd != nil {
		b.PeriodEnd = pEnd.UTC()
	}
	return &b, nil
}

func (s *Store) ResetSpend(ctx context.Context, userID string) error {
	userID = normalizeID(userID)
	loc := s.getLocation()
	now := time.Now().In(loc)

	var periodType string
	if err := s.pool.QueryRow(ctx, `SELECT period_type FROM budgets WHERE user_id = $1`, userID).Scan(&periodType); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("postgres: reading budget period type: %w", err)
		}
	}
	if periodType == "" {
		periodType = "daily"
	}
	periodKey := currentPeriodKey(periodType, loc, now)
	nowUTC := time.Now().UTC()

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("postgres: begin reset spend tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		UPDATE daily_spend SET spent_usd = 0, tokens_used = 0, updated_at = $1
		WHERE user_id = $2 AND period_key = $3
	`, nowUTC, userID, periodKey); err != nil {
		return fmt.Errorf("postgres: resetting spend: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE budgets SET soft_blocked = FALSE, soft_blocked_at = NULL, updated_at = $1
		WHERE user_id = $2
	`, nowUTC, userID); err != nil {
		return fmt.Errorf("postgres: clearing soft block: %w", err)
	}

	return tx.Commit(ctx)
}

func (s *Store) GetSpendHistory(ctx context.Context, userID string, days int) ([]storage.DailySpendRecord, error) {
	userID = normalizeID(userID)
	loc := s.getLocation()
	now := time.Now().In(loc)
	today := now.Format("2006-01-02")
	startDate := now.AddDate(0, 0, -days).Format("2006-01-02")

	rows, err := s.pool.Query(ctx, `
		SELECT
			REPLACE(period_key, 'hist:', '') AS day_key,
			SUM(spent_usd),
			SUM(all_tokens_used)
		FROM daily_spend
		WHERE user_id = $1
			AND (period_key ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' OR period_key ~ '^hist:[0-9]{4}-[0-9]{2}-[0-9]{2}$')
			AND REPLACE(period_key, 'hist:', '') < $2
			AND REPLACE(period_key, 'hist:', '') >= $3
			AND (spent_usd > 0 OR all_tokens_used > 0)
		GROUP BY day_key
		ORDER BY day_key ASC
	`, userID, today, startDate)
	if err != nil {
		return nil, fmt.Errorf("postgres: getting spend history: %w", err)
	}
	defer rows.Close()

	var records []storage.DailySpendRecord
	for rows.Next() {
		var r storage.DailySpendRecord
		if err := rows.Scan(&r.Date, &r.SpendUSD, &r.TokenCount); err != nil {
			return nil, fmt.Errorf("postgres: scanning spend history: %w", err)
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// ──────────────────────────────────────────
// Grants
// ──────────────────────────────────────────

func (s *Store) CreateGrant(ctx context.Context, grant *storage.GrantRecord) error {
	if grant == nil || grant.UserID == "" {
		return fmt.Errorf("postgres: user_id is required for grant")
	}
	if grant.ID == "" {
		grant.ID = uuid.New().String()
	}
	if grant.CreatedAt.IsZero() {
		grant.CreatedAt = time.Now().UTC()
	}
	grant.UserID = normalizeID(grant.UserID)

	var startsPtr *time.Time
	if !grant.StartsAt.IsZero() {
		t := grant.StartsAt.UTC()
		startsPtr = &t
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("postgres: begin create grant tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := ensureUserExistsTx(ctx, tx, grant.UserID); err != nil {
		return fmt.Errorf("postgres: ensuring user for grant: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO grants (
			id, user_id, amount_usd, spent_usd, reason, granted_by, starts_at, expires_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`,
		grant.ID,
		grant.UserID,
		grant.AmountUSD,
		grant.SpentUSD,
		grant.Reason,
		grant.GrantedBy,
		startsPtr,
		grant.ExpiresAt.UTC(),
		grant.CreatedAt.UTC(),
	); err != nil {
		return fmt.Errorf("postgres: creating grant: %w", err)
	}

	return tx.Commit(ctx)
}

func (s *Store) ListGrants(ctx context.Context, userID string, activeOnly bool) ([]*storage.GrantRecord, error) {
	userID = normalizeID(userID)
	now := time.Now().UTC()

	var rows pgx.Rows
	var err error
	if activeOnly {
		rows, err = s.pool.Query(ctx, `
			SELECT id, user_id, amount_usd, spent_usd, reason, granted_by, starts_at, expires_at, created_at
			FROM grants
			WHERE user_id = $1 AND expires_at > $2 AND spent_usd < amount_usd
			ORDER BY expires_at ASC
		`, userID, now)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT id, user_id, amount_usd, spent_usd, reason, granted_by, starts_at, expires_at, created_at
			FROM grants
			WHERE user_id = $1
			ORDER BY created_at DESC
		`, userID)
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: listing grants: %w", err)
	}
	defer rows.Close()

	var grants []*storage.GrantRecord
	for rows.Next() {
		var (
			g        storage.GrantRecord
			startsAt *time.Time
		)
		if err := rows.Scan(
			&g.ID,
			&g.UserID,
			&g.AmountUSD,
			&g.SpentUSD,
			&g.Reason,
			&g.GrantedBy,
			&startsAt,
			&g.ExpiresAt,
			&g.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("postgres: scanning grant: %w", err)
		}
		if startsAt != nil {
			g.StartsAt = startsAt.UTC()
		}
		g.ExpiresAt = g.ExpiresAt.UTC()
		g.CreatedAt = g.CreatedAt.UTC()

		if activeOnly && !g.StartsAt.IsZero() && g.StartsAt.After(now) {
			continue
		}
		grants = append(grants, &g)
	}
	return grants, rows.Err()
}

func (s *Store) RevokeGrant(ctx context.Context, userID, grantID string) error {
	userID = normalizeID(userID)
	_, err := s.pool.Exec(ctx,
		`UPDATE grants SET expires_at = $1 WHERE user_id = $2 AND id = $3`,
		time.Now().UTC(), userID, grantID,
	)
	if err != nil {
		return fmt.Errorf("postgres: revoking grant: %w", err)
	}
	return nil
}

func (s *Store) GetGrant(ctx context.Context, userID, grantID string) (*storage.GrantRecord, error) {
	userID = normalizeID(userID)
	var (
		g        storage.GrantRecord
		startsAt *time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT id, user_id, amount_usd, spent_usd, reason, granted_by, starts_at, expires_at, created_at
		FROM grants WHERE user_id = $1 AND id = $2
	`, userID, grantID).Scan(
		&g.ID, &g.UserID, &g.AmountUSD, &g.SpentUSD, &g.Reason, &g.GrantedBy,
		&startsAt, &g.ExpiresAt, &g.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("postgres: grant %s: %w", grantID, storage.ErrNotFound)
		}
		return nil, fmt.Errorf("postgres: getting grant: %w", err)
	}
	if startsAt != nil {
		g.StartsAt = startsAt.UTC()
	}
	g.ExpiresAt = g.ExpiresAt.UTC()
	g.CreatedAt = g.CreatedAt.UTC()
	return &g, nil
}

// ──────────────────────────────────────────
// Model Limits
// ──────────────────────────────────────────

func (s *Store) SetModelLimit(ctx context.Context, limit *storage.ModelLimitRecord) error {
	if limit == nil || limit.UserID == "" || limit.ModelPrefix == "" {
		return fmt.Errorf("postgres: user_id and model_prefix are required")
	}
	now := time.Now().UTC()
	if limit.CreatedAt.IsZero() {
		limit.CreatedAt = now
	}
	limit.UpdatedAt = now
	limit.UserID = normalizeID(limit.UserID)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("postgres: begin set model limit tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := ensureUserExistsTx(ctx, tx, limit.UserID); err != nil {
		return fmt.Errorf("postgres: ensuring user for model limit: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO model_limits (user_id, model_prefix, max_daily_usd, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (user_id, model_prefix) DO UPDATE SET
			max_daily_usd = EXCLUDED.max_daily_usd,
			updated_at = EXCLUDED.updated_at
	`, limit.UserID, limit.ModelPrefix, limit.MaxDailyUSD, limit.CreatedAt.UTC(), limit.UpdatedAt.UTC()); err != nil {
		return fmt.Errorf("postgres: setting model limit: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *Store) GetModelLimits(ctx context.Context, userID string) ([]*storage.ModelLimitRecord, error) {
	userID = normalizeID(userID)
	rows, err := s.pool.Query(ctx, `
		SELECT user_id, model_prefix, max_daily_usd, created_at, updated_at
		FROM model_limits WHERE user_id = $1 ORDER BY model_prefix ASC
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("postgres: getting model limits: %w", err)
	}
	defer rows.Close()

	var limits []*storage.ModelLimitRecord
	for rows.Next() {
		var l storage.ModelLimitRecord
		if err := rows.Scan(&l.UserID, &l.ModelPrefix, &l.MaxDailyUSD, &l.CreatedAt, &l.UpdatedAt); err != nil {
			return nil, fmt.Errorf("postgres: scanning model limit: %w", err)
		}
		l.CreatedAt = l.CreatedAt.UTC()
		l.UpdatedAt = l.UpdatedAt.UTC()
		limits = append(limits, &l)
	}
	return limits, rows.Err()
}

func (s *Store) DeleteModelLimit(ctx context.Context, userID, modelPrefix string) error {
	userID = normalizeID(userID)
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM model_limits WHERE user_id = $1 AND model_prefix = $2`,
		userID, modelPrefix,
	); err != nil {
		return fmt.Errorf("postgres: deleting model limit: %w", err)
	}
	return nil
}

// ──────────────────────────────────────────
// Budget Enforcement
// ──────────────────────────────────────────

func (s *Store) CheckBudget(ctx context.Context, userID string, estimatedCostUSD float64) (*storage.BudgetCheckResult, error) {
	userID = normalizeID(userID)

	user, err := s.GetUser(ctx, userID)
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			return nil, fmt.Errorf("postgres: verifying user status: %w", err)
		}
	} else if user != nil && user.Status == storage.StatusInactive {
		return &storage.BudgetCheckResult{
			Allowed:       false,
			Reason:        billing.ReasonNoBudget,
			RemainingUSD:  0,
			EstimatedCost: estimatedCostUSD,
		}, nil
	}

	var softBlocked bool
	if err := s.pool.QueryRow(ctx, `SELECT soft_blocked FROM budgets WHERE user_id = $1`, userID).Scan(&softBlocked); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("postgres: checking soft_blocked: %w", err)
		}
	}
	if softBlocked {
		return &storage.BudgetCheckResult{
			Allowed:       false,
			Reason:        billing.ReasonSoftBlocked,
			RemainingUSD:  0,
			EstimatedCost: estimatedCostUSD,
		}, nil
	}

	grants, err := s.ListGrants(ctx, userID, true)
	if err != nil {
		return nil, err
	}
	var grantsRemaining float64
	for _, g := range grants {
		grantsRemaining += g.Remaining()
	}

	var budgetRemaining float64
	budget, err := s.GetBudget(ctx, userID)
	if err != nil {
		return nil, err
	}
	if budget != nil {
		budgetRemaining = budget.LimitUSD - budget.SpentUSD
		if budgetRemaining < 0 {
			budgetRemaining = 0
		}
	}

	totalRemaining := grantsRemaining + budgetRemaining
	allowed := totalRemaining >= estimatedCostUSD
	reason := billing.ReasonAllowed
	if !allowed {
		if budget == nil && grantsRemaining == 0 {
			reason = billing.ReasonNoBudget
		} else {
			reason = billing.ReasonBudgetExhausted
		}
	}

	return &storage.BudgetCheckResult{
		Allowed:       allowed,
		Reason:        reason,
		RemainingUSD:  totalRemaining,
		GrantsUSD:     grantsRemaining,
		BudgetUSD:     budgetRemaining,
		EstimatedCost: estimatedCostUSD,
	}, nil
}

// computeWaterfall calculates the recurring budget charge and overflow grant deductions.
func computeWaterfall(costUSD float64, tokens int64, budgetAvailable float64, grantAmounts []float64) (budgetCharge float64, budgetTokens int64, grantDeducts []float64, unabsorbed float64) {
	budgetDeduct := min(costUSD, max(0, budgetAvailable))

	var grantCoverage float64
	for _, avail := range grantAmounts {
		if avail > 0 {
			grantCoverage += avail
		}
	}

	overflow := max(0, costUSD-budgetDeduct)
	unabsorbedFromGrants := max(0, overflow-grantCoverage)
	budgetCharge = budgetDeduct + unabsorbedFromGrants

	budgetTokens = tokens
	if costUSD > 0 && budgetCharge < costUSD {
		budgetTokens = int64(math.Round(float64(tokens) * (budgetCharge / costUSD)))
	}

	remaining := costUSD - budgetCharge
	grantDeducts = make([]float64, len(grantAmounts))
	for i, avail := range grantAmounts {
		if remaining <= 0 {
			break
		}
		if avail <= 0 {
			continue
		}
		d := min(remaining, avail)
		grantDeducts[i] = d
		remaining -= d
	}
	unabsorbed = remaining
	return budgetCharge, budgetTokens, grantDeducts, unabsorbed
}

func (s *Store) DeductSpend(ctx context.Context, userID string, costUSD float64, tokens int64) error {
	if costUSD < 0 {
		return fmt.Errorf("postgres: negative cost not allowed: %f", costUSD)
	}
	if costUSD == 0 && tokens == 0 {
		return nil
	}

	userID = normalizeID(userID)
	loc := s.getLocation()
	now := time.Now().In(loc)
	nowUTC := now.UTC()

	txCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	tx, err := s.pool.BeginTx(txCtx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("postgres: starting deduct tx: %w", err)
	}
	defer func() { _ = tx.Rollback(txCtx) }()

	// Lock budget config row.
	var (
		limitUSD   float64
		periodType string
	)
	hasConfig := true
	err = tx.QueryRow(txCtx,
		`SELECT limit_usd, period_type FROM budgets WHERE user_id = $1 FOR UPDATE`,
		userID,
	).Scan(&limitUSD, &periodType)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			hasConfig = false
		} else {
			return fmt.Errorf("postgres: reading budget config in tx: %w", err)
		}
	}
	if periodType == "" {
		periodType = "daily"
	}
	periodKey := currentPeriodKey(periodType, loc, now)

	// Lock active grants ordered by earliest expiration.
	type activeGrant struct {
		id        string
		available float64
	}
	grantsRows, err := tx.Query(txCtx, `
		SELECT id, amount_usd, spent_usd, starts_at
		FROM grants
		WHERE user_id = $1 AND expires_at > $2 AND spent_usd < amount_usd
		ORDER BY expires_at ASC
		FOR UPDATE
	`, userID, nowUTC)
	if err != nil {
		return fmt.Errorf("postgres: reading grants in tx: %w", err)
	}

	var grants []activeGrant
	for grantsRows.Next() {
		var (
			id               string
			amountUSD, spent float64
			startsAt         *time.Time
		)
		if err := grantsRows.Scan(&id, &amountUSD, &spent, &startsAt); err != nil {
			grantsRows.Close()
			return fmt.Errorf("postgres: scanning grant in tx: %w", err)
		}
		if startsAt != nil && startsAt.After(nowUTC) {
			continue
		}
		grants = append(grants, activeGrant{id: id, available: amountUSD - spent})
	}
	if err := grantsRows.Err(); err != nil {
		grantsRows.Close()
		return fmt.Errorf("postgres: iterating grants in tx: %w", err)
	}
	grantsRows.Close()

	// Lock current period spend row.
	var currentSpentUSD float64
	hasPeriod := true
	err = tx.QueryRow(txCtx, `
		SELECT spent_usd FROM daily_spend
		WHERE user_id = $1 AND period_key = $2
		FOR UPDATE
	`, userID, periodKey).Scan(&currentSpentUSD)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			hasPeriod = false
		} else {
			return fmt.Errorf("postgres: reading daily_spend in tx: %w", err)
		}
	}

	grantAvail := make([]float64, len(grants))
	for i, g := range grants {
		grantAvail[i] = g.available
	}

	remaining := costUSD
	if hasConfig || hasPeriod {
		budgetAvailable := max(0, limitUSD-currentSpentUSD)
		budgetCharge, budgetTokens, grantDeducts, unabsorbed := computeWaterfall(costUSD, tokens, budgetAvailable, grantAvail)

		if !hasPeriod {
			if err := ensureUserExistsTx(txCtx, tx, userID); err != nil {
				return fmt.Errorf("postgres: ensuring user in deduct tx: %w", err)
			}
			if _, err := tx.Exec(txCtx, `
				INSERT INTO daily_spend (
					user_id, period_key, limit_usd, spent_usd, tokens_used, all_tokens_used, period_type, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			`, userID, periodKey, limitUSD, budgetCharge, budgetTokens, tokens, periodType, nowUTC); err != nil {
				return fmt.Errorf("postgres: creating daily_spend in tx: %w", err)
			}
		} else {
			if _, err := tx.Exec(txCtx, `
				UPDATE daily_spend SET
					spent_usd = spent_usd + $1,
					tokens_used = tokens_used + $2,
					all_tokens_used = all_tokens_used + $3,
					updated_at = $4
				WHERE user_id = $5 AND period_key = $6
			`, budgetCharge, budgetTokens, tokens, nowUTC, userID, periodKey); err != nil {
				return fmt.Errorf("postgres: updating daily_spend in tx: %w", err)
			}
		}

		// Also upsert daily history row under hist:YYYY-MM-DD for weekly/monthly
		// users so GetSpendHistory returns accurate daily breakdown rows without
		// colliding with the bare YYYY-MM-DD daily budget enforcement key.
		if periodType != "daily" {
			dailyKey := "hist:" + now.Format("2006-01-02")
			if err := ensureUserExistsTx(txCtx, tx, userID); err != nil {
				return fmt.Errorf("postgres: ensuring user for daily history in deduct tx: %w", err)
			}
			if _, err := tx.Exec(txCtx, `
				INSERT INTO daily_spend (
					user_id, period_key, limit_usd, spent_usd, tokens_used, all_tokens_used, period_type, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, 'daily', $7)
				ON CONFLICT (user_id, period_key) DO UPDATE SET
					spent_usd = daily_spend.spent_usd + EXCLUDED.spent_usd,
					tokens_used = daily_spend.tokens_used + EXCLUDED.tokens_used,
					all_tokens_used = daily_spend.all_tokens_used + EXCLUDED.all_tokens_used,
					updated_at = EXCLUDED.updated_at
			`, userID, dailyKey, limitUSD, budgetCharge, budgetTokens, tokens, nowUTC); err != nil {
				return fmt.Errorf("postgres: upserting daily history row in deduct tx: %w", err)
			}
		}

		for i, d := range grantDeducts {
			if d <= 0 {
				continue
			}
			if _, err := tx.Exec(txCtx, `UPDATE grants SET spent_usd = spent_usd + $1 WHERE id = $2`, d, grants[i].id); err != nil {
				return fmt.Errorf("postgres: updating grant spend in tx: %w", err)
			}
		}
		remaining = unabsorbed
	} else {
		// No recurring budget configured — deduct purely from active grants.
		for _, g := range grants {
			if remaining <= 0 {
				break
			}
			if g.available <= 0 {
				continue
			}
			d := min(remaining, g.available)
			if _, err := tx.Exec(txCtx, `UPDATE grants SET spent_usd = spent_usd + $1 WHERE id = $2`, d, g.id); err != nil {
				return fmt.Errorf("postgres: updating grant spend in tx: %w", err)
			}
			remaining -= d
		}
	}

	if remaining > 0.000001 {
		slog.Warn("deduct_spend: unabsorbed cost — balance exhausted by concurrent request; user soft-blocked",
			"user_id", userID,
			"total_cost_usd", costUSD,
			"unabsorbed_usd", remaining,
		)
		_, _ = tx.Exec(txCtx,
			`UPDATE budgets SET soft_blocked = TRUE, soft_blocked_at = $1, updated_at = $1 WHERE user_id = $2`,
			nowUTC, userID,
		)
	}

	return tx.Commit(txCtx)
}

// ──────────────────────────────────────────
// Task Budgets
// ──────────────────────────────────────────

func (s *Store) CreateTaskBudget(ctx context.Context, budget *storage.TaskBudget) error {
	if budget == nil {
		return fmt.Errorf("postgres: task budget is nil")
	}
	if err := budget.Validate(); err != nil {
		return fmt.Errorf("postgres: invalid task budget: %w", err)
	}
	if budget.CreatedAt.IsZero() {
		budget.CreatedAt = time.Now().UTC()
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO task_budgets (task_id, user_id, limit_usd, spent_usd, created_at, expires_at)
		VALUES ($1, $2, $3, 0.0, $4, $5)
	`, budget.TaskID, normalizeID(budget.UserID), budget.LimitUSD, budget.CreatedAt.UTC(), budget.ExpiresAt.UTC())
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("postgres: %w: task budget %s", storage.ErrAlreadyExists, budget.TaskID)
		}
		return fmt.Errorf("postgres: creating task budget: %w", err)
	}
	return nil
}

func (s *Store) GetTaskBudget(ctx context.Context, taskID string) (*storage.TaskBudget, error) {
	if taskID == "" {
		return nil, fmt.Errorf("postgres: task_id is required")
	}

	var b storage.TaskBudget
	err := s.pool.QueryRow(ctx, `
		SELECT task_id, user_id, limit_usd, spent_usd, created_at, expires_at
		FROM task_budgets WHERE task_id = $1
	`, taskID).Scan(&b.TaskID, &b.UserID, &b.LimitUSD, &b.SpentUSD, &b.CreatedAt, &b.ExpiresAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, fmt.Errorf("postgres: getting task budget: %w", err)
	}
	b.CreatedAt = b.CreatedAt.UTC()
	b.ExpiresAt = b.ExpiresAt.UTC()
	return &b, nil
}

func (s *Store) DeleteTaskBudget(ctx context.Context, taskID string) error {
	if taskID == "" {
		return fmt.Errorf("postgres: task_id is required")
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM task_budgets WHERE task_id = $1`, taskID); err != nil {
		return fmt.Errorf("postgres: deleting task budget: %w", err)
	}
	return nil
}

func (s *Store) CheckTaskBudget(ctx context.Context, taskID string, estimatedCostUSD float64) (*storage.TaskBudgetCheckResult, error) {
	budget, err := s.GetTaskBudget(ctx, taskID)
	if err != nil {
		return nil, err
	}

	if budget.IsExpired() {
		return &billing.TaskBudgetCheckResult{
			Allowed:      false,
			Reason:       billing.ReasonTaskBudgetExpired,
			RemainingUSD: 0,
			LimitUSD:     budget.LimitUSD,
			SpentUSD:     budget.SpentUSD,
		}, nil
	}

	remaining := budget.Remaining()
	if remaining < estimatedCostUSD {
		return &billing.TaskBudgetCheckResult{
			Allowed:      false,
			Reason:       billing.ReasonTaskBudgetExhausted,
			RemainingUSD: remaining,
			LimitUSD:     budget.LimitUSD,
			SpentUSD:     budget.SpentUSD,
		}, nil
	}

	return &billing.TaskBudgetCheckResult{
		Allowed:      true,
		RemainingUSD: remaining,
		LimitUSD:     budget.LimitUSD,
		SpentUSD:     budget.SpentUSD,
	}, nil
}

func (s *Store) DeductTaskSpend(ctx context.Context, taskID string, costUSD float64) error {
	if taskID == "" {
		return fmt.Errorf("postgres: task_id is required")
	}
	if costUSD < 0 {
		return fmt.Errorf("postgres: cost must be non-negative, got %.6f", costUSD)
	}
	if costUSD == 0 {
		return nil
	}

	tag, err := s.pool.Exec(ctx,
		`UPDATE task_budgets SET spent_usd = spent_usd + $1 WHERE task_id = $2`,
		costUSD, taskID,
	)
	if err != nil {
		return fmt.Errorf("postgres: deducting task spend: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: no budget for task %q: %w", taskID, storage.ErrNotFound)
	}
	return nil
}

// ──────────────────────────────────────────
// Rate Limiting
// ──────────────────────────────────────────

func (s *Store) CheckRateLimit(ctx context.Context, userID string) (bool, int, int, error) {
	userID = normalizeID(userID)

	limit := defaultRateLimit
	user, err := s.GetUser(ctx, userID)
	if err == nil && user != nil && user.RateLimit != nil && *user.RateLimit > 0 {
		limit = *user.RateLimit
	}

	now := time.Now().UTC()
	windowKey := fmt.Sprintf("%s:%s", userID, now.Format("2006-01-02T15:04"))

	var count int
	err = s.pool.QueryRow(ctx, `
		INSERT INTO rate_limits (window_key, request_count, updated_at)
		VALUES ($1, 1, $2)
		ON CONFLICT (window_key) DO UPDATE SET
			request_count = rate_limits.request_count + 1,
			updated_at = EXCLUDED.updated_at
		RETURNING request_count
	`, windowKey, now).Scan(&count)
	if err != nil {
		return false, 0, 0, fmt.Errorf("postgres: checking rate limit: %w", err)
	}

	return count <= limit, count, limit, nil
}

// CleanupExpiredRateLimits deletes rate_limits rows older than 5 minutes.
func (s *Store) CleanupExpiredRateLimits(ctx context.Context) (int64, error) {
	cutoff := time.Now().UTC().Add(-5 * time.Minute)
	tag, err := s.pool.Exec(ctx, `DELETE FROM rate_limits WHERE updated_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("postgres: cleaning up expired rate limits: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ──────────────────────────────────────────
// Audit Log
// ──────────────────────────────────────────

func (s *Store) LogAction(ctx context.Context, entry *storage.AuditRecord) error {
	if entry == nil {
		return nil
	}
	if entry.ID == "" {
		entry.ID = uuid.New().String()
	}
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	uid := normalizeID(entry.UserID)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("postgres: begin audit tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := ensureUserExistsTx(ctx, tx, uid); err != nil {
		return fmt.Errorf("postgres: ensuring user for audit log: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_logs (id, user_id, actor_email, action, details, timestamp)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, entry.ID, uid, entry.ActorEmail, entry.Action, entry.Details, entry.Timestamp.UTC()); err != nil {
		return fmt.Errorf("postgres: logging user audit: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *Store) LogGlobalAction(ctx context.Context, entry *storage.AuditRecord) error {
	if entry == nil {
		return nil
	}
	if entry.ID == "" {
		entry.ID = uuid.New().String()
	}
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}

	if _, err := s.pool.Exec(ctx, `
		INSERT INTO global_audit_logs (id, user_id, actor_email, action, details, timestamp)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, entry.ID, normalizeID(entry.UserID), entry.ActorEmail, entry.Action, entry.Details, entry.Timestamp.UTC()); err != nil {
		return fmt.Errorf("postgres: logging global audit: %w", err)
	}
	return nil
}

func (s *Store) ListAuditLog(ctx context.Context, userID string, limit int) ([]*storage.AuditRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	userID = normalizeID(userID)

	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, actor_email, action, details, timestamp
		FROM audit_logs WHERE user_id = $1 ORDER BY timestamp DESC LIMIT $2
	`, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("postgres: listing audit log: %w", err)
	}
	defer rows.Close()

	var records []*storage.AuditRecord
	for rows.Next() {
		var r storage.AuditRecord
		if err := rows.Scan(&r.ID, &r.UserID, &r.ActorEmail, &r.Action, &r.Details, &r.Timestamp); err != nil {
			return nil, fmt.Errorf("postgres: scanning audit log: %w", err)
		}
		r.Timestamp = r.Timestamp.UTC()
		records = append(records, &r)
	}
	return records, rows.Err()
}
