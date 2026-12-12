// Package postgres provides PostgreSQL-backed storage implementations for
// Candela using pgx/v5. It implements storage.TraceStore, storage.UserStore,
// storage.ProjectStore, storage.SessionStore, storage.SpendOutbox, and
// catalog.ModelCatalogStore.
package postgres

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/candelahq/candela/pkg/storage"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

const (
	defaultMaxConns       int32 = 8
	defaultRetentionDays        = 7
	defaultUserCacheTTL         = 20 * time.Second
	defaultPartitionAhead       = 3
)

// Config holds PostgreSQL connection, pool, retention, and cache settings.
type Config struct {
	DSN                        string        `yaml:"dsn"`
	MaxConns                   int32         `yaml:"max_conns"`                      // default: 8
	MinConns                   int32         `yaml:"min_conns"`                      // default: 1
	RetentionDays              int           `yaml:"retention_days"`                 // default: 7
	UserCacheTTL               time.Duration `yaml:"user_cache_ttl"`                 // default: 20s
	IncludeContent             bool          `yaml:"include_content"`                // default: false (Zero-PHI)
	DisablePartitions          bool          `yaml:"disable_partitions"`             // skip initial & background partition maintenance
	RequireDorisSyncBeforeDrop bool          `yaml:"require_doris_sync_before_drop"` // gate partition drops on doris_sync_cursor (tiered mode)
}

// Store implements Candela's PostgreSQL storage layer.
type Store struct {
	pool                       *pgxpool.Pool
	cfg                        Config
	budgetLocMu                sync.RWMutex
	budgetLoc                  *time.Location
	includePhi                 bool
	retentionDays              int
	requireDorisSyncBeforeDrop bool

	userCache *userTTLCache

	partMu     sync.Mutex
	partCancel context.CancelFunc
	partWG     sync.WaitGroup
	closeOnce  sync.Once
}

// New connects to PostgreSQL, runs embedded migrations, ensures initial span
// partitions, and starts the hourly partition maintenance goroutine.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, fmt.Errorf("postgres: dsn is required")
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("postgres: parsing dsn: %w", err)
	}

	if cfg.MaxConns <= 0 {
		cfg.MaxConns = defaultMaxConns
	}
	poolCfg.MaxConns = cfg.MaxConns
	if cfg.MinConns > 0 {
		poolCfg.MinConns = cfg.MinConns
	} else {
		poolCfg.MinConns = 1
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: creating pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: ping failed: %w", err)
	}

	s, err := NewWithPool(ctx, pool, cfg)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// NewWithPool initializes a Store on an existing pgxpool.Pool, runs migrations,
// and starts partition maintenance unless DisablePartitions is true.
func NewWithPool(ctx context.Context, pool *pgxpool.Pool, cfg Config) (*Store, error) {
	if pool == nil {
		return nil, fmt.Errorf("postgres: pool is nil")
	}
	if cfg.RetentionDays <= 0 {
		cfg.RetentionDays = defaultRetentionDays
	}
	if cfg.UserCacheTTL <= 0 {
		cfg.UserCacheTTL = defaultUserCacheTTL
	}

	s := &Store{
		pool:                       pool,
		cfg:                        cfg,
		budgetLoc:                  time.UTC,
		includePhi:                 cfg.IncludeContent,
		retentionDays:              cfg.RetentionDays,
		requireDorisSyncBeforeDrop: cfg.RequireDorisSyncBeforeDrop,
		userCache:                  newUserTTLCache(cfg.UserCacheTTL),
	}

	if err := s.Migrate(ctx); err != nil {
		return nil, fmt.Errorf("postgres: migrate: %w", err)
	}

	if !cfg.DisablePartitions {
		if err := s.EnsurePartitions(ctx, time.Now().UTC()); err != nil {
			return nil, fmt.Errorf("postgres: initial partitions: %w", err)
		}
		s.startPartitionMaintainer()
	}

	return s, nil
}

// Pool returns the underlying pgxpool.Pool.
func (s *Store) Pool() *pgxpool.Pool {
	return s.pool
}

// SetBudgetLocation configures the timezone for recurring budget period boundaries.
func (s *Store) SetBudgetLocation(loc *time.Location) {
	s.budgetLocMu.Lock()
	defer s.budgetLocMu.Unlock()
	if loc == nil {
		loc = time.UTC
	}
	s.budgetLoc = loc
}

func (s *Store) getLocation() *time.Location {
	s.budgetLocMu.RLock()
	defer s.budgetLocMu.RUnlock()
	if s.budgetLoc == nil {
		return time.UTC
	}
	return s.budgetLoc
}

// Ping verifies PostgreSQL connectivity.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// Close stops background workers and closes the connection pool.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		if s.partCancel != nil {
			s.partCancel()
		}
		s.partWG.Wait()
		if s.pool != nil {
			s.pool.Close()
		}
	})
	return nil
}

// Migrate executes all embedded SQL migration files idempotently under an advisory lock.
func (s *Store) Migrate(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquiring migration conn: %w", err)
	}
	defer conn.Release()

	const migrationLockKey = "candela_schema_migrations"
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtext($1))`, migrationLockKey); err != nil {
		return fmt.Errorf("acquiring migration lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtext($1))`, migrationLockKey)
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		return fmt.Errorf("creating schema_migrations table: %w", err)
	}

	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("reading embedded migrations: %w", err)
	}

	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	for _, name := range files {
		var exists bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = $1)`, name).Scan(&exists); err != nil {
			return fmt.Errorf("checking migration %s: %w", name, err)
		}
		if exists {
			continue
		}

		sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return fmt.Errorf("reading migration %s: %w", name, err)
		}

		tx, err := conn.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin migration tx %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("executing migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, name); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("recording migration %s: %w", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
		slog.Info("postgres: applied migration", "version", name)
	}

	return nil
}

// userTTLCache caches UserRecord lookups by ID and email for a short TTL.
type userTTLCache struct {
	mu      sync.RWMutex
	ttl     time.Duration
	gen     uint64
	entries map[string]cachedUser
}

type cachedUser struct {
	record    *storage.UserRecord
	expiresAt time.Time
}

func newUserTTLCache(ttl time.Duration) *userTTLCache {
	return &userTTLCache{
		ttl:     ttl,
		entries: make(map[string]cachedUser),
	}
}

func (c *userTTLCache) generation() uint64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	g := c.gen
	c.mu.RUnlock()
	return g
}

func (c *userTTLCache) get(key string) (*storage.UserRecord, bool) {
	if c == nil || c.ttl <= 0 {
		return nil, false
	}
	now := time.Now()
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		if ok {
			c.mu.Lock()
			if cur, exists := c.entries[key]; exists && now.After(cur.expiresAt) {
				delete(c.entries, key)
			}
			c.mu.Unlock()
		}
		return nil, false
	}
	return cloneUserRecord(entry.record), true
}

func (c *userTTLCache) set(u *storage.UserRecord) {
	if c == nil || c.ttl <= 0 || u == nil {
		return
	}
	c.mu.Lock()
	c.setLocked(u)
	c.mu.Unlock()
}

func (c *userTTLCache) setIfGen(u *storage.UserRecord, expectedGen uint64) {
	if c == nil || c.ttl <= 0 || u == nil {
		return
	}
	c.mu.Lock()
	if c.gen == expectedGen {
		c.setLocked(u)
	}
	c.mu.Unlock()
}

func (c *userTTLCache) setLocked(u *storage.UserRecord) {
	exp := time.Now().Add(c.ttl)
	cloned := cloneUserRecord(u)
	if u.ID != "" {
		c.entries[normalizeID(u.ID)] = cachedUser{record: cloned, expiresAt: exp}
	}
	if u.Email != "" {
		c.entries[normalizeID(u.Email)] = cachedUser{record: cloneUserRecord(cloned), expiresAt: exp}
	}
}

func (c *userTTLCache) invalidate(keys ...string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	for _, k := range keys {
		if k != "" {
			delete(c.entries, normalizeID(k))
		}
	}
	c.mu.Unlock()
}

func cloneUserRecord(u *storage.UserRecord) *storage.UserRecord {
	if u == nil {
		return nil
	}
	cp := *u
	if u.DisplayName != nil {
		dn := *u.DisplayName
		cp.DisplayName = &dn
	}
	if u.RateLimit != nil {
		rl := *u.RateLimit
		cp.RateLimit = &rl
	}
	if u.AccessTags != nil {
		cp.AccessTags = make([]string, len(u.AccessTags))
		copy(cp.AccessTags, u.AccessTags)
	}
	return &cp
}

func normalizeID(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}
