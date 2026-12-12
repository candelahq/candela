package postgres

import (
	"context"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

func TestEmbeddedMigrationsContainRequiredTables(t *testing.T) {
	raw, err := migrationsFS.ReadFile("migrations/001_init.sql")
	if err != nil {
		t.Fatalf("reading 001_init.sql: %v", err)
	}
	sql := string(raw)
	required := []string{
		"CREATE TABLE IF NOT EXISTS users",
		"CREATE TABLE IF NOT EXISTS budgets",
		"CREATE TABLE IF NOT EXISTS grants",
		"CREATE TABLE IF NOT EXISTS model_limits",
		"CREATE TABLE IF NOT EXISTS daily_spend",
		"CREATE TABLE IF NOT EXISTS task_budgets",
		"CREATE TABLE IF NOT EXISTS rate_limits",
		"CREATE TABLE IF NOT EXISTS audit_logs",
		"CREATE TABLE IF NOT EXISTS global_audit_logs",
		"CREATE TABLE IF NOT EXISTS catalog_models",
		"CREATE TABLE IF NOT EXISTS projects",
		"CREATE TABLE IF NOT EXISTS api_keys",
		"CREATE TABLE IF NOT EXISTS spend_outbox",
		"CREATE TABLE IF NOT EXISTS sessions",
		"CREATE TABLE IF NOT EXISTS doris_sync_cursor",
		"CREATE TABLE IF NOT EXISTS spans",
		"PARTITION BY RANGE (start_time)",
	}
	for _, needle := range required {
		if !strings.Contains(sql, needle) {
			t.Errorf("migration missing %q", needle)
		}
	}
}

func TestPartitionHelpers(t *testing.T) {
	ts := time.Date(2026, 12, 12, 18, 30, 0, 0, time.FixedZone("EST", -5*3600))
	name := partitionNameForDate(ts)
	if name != "spans_2026_12_12" {
		t.Errorf("partitionNameForDate = %q, want spans_2026_12_12", name)
	}

	// Next UTC day crossing
	tsLate := time.Date(2026, 12, 12, 22, 0, 0, 0, time.FixedZone("EST", -5*3600)) // 2026-12-13T03:00:00Z
	if got := partitionNameForDate(tsLate); got != "spans_2026_12_13" {
		t.Errorf("partitionNameForDate UTC rollover = %q, want spans_2026_12_13", got)
	}

	start, end := partitionBoundsForDate(ts)
	if start.Format(time.RFC3339) != "2026-12-12T00:00:00Z" {
		t.Errorf("start = %s", start.Format(time.RFC3339))
	}
	if end.Format(time.RFC3339) != "2026-12-13T00:00:00Z" {
		t.Errorf("end = %s", end.Format(time.RFC3339))
	}

	parsed, ok := parsePartitionDate("spans_2026_12_12")
	if !ok || !parsed.Equal(start) {
		t.Errorf("parsePartitionDate = (%v, %v), want (%v, true)", parsed, ok, start)
	}
	if _, ok := parsePartitionDate("spans_default"); ok {
		t.Error("expected non-daily partition name to return ok=false")
	}
}

func TestUserTTLCache(t *testing.T) {
	c := newUserTTLCache(50 * time.Millisecond)
	dn := "Alice"
	rl := 120
	u := &storage.UserRecord{
		ID:          "usr-1",
		Email:       "Alice@Example.com",
		DisplayName: &dn,
		Role:        storage.RoleAdmin,
		Status:      storage.StatusActive,
		AccessTags:  []string{"tier-a"},
		RateLimit:   &rl,
	}
	c.set(u)

	got, ok := c.get("usr-1")
	if !ok || got.Email != "Alice@Example.com" || *got.DisplayName != "Alice" {
		t.Fatalf("cache hit by ID failed: %+v ok=%v", got, ok)
	}
	// Mutating returned record must not corrupt cached copy.
	got.AccessTags[0] = "mutated"
	got2, ok := c.get("alice@example.com")
	if !ok || got2.AccessTags[0] != "tier-a" {
		t.Fatalf("cache isolation/email lookup failed: %+v ok=%v", got2, ok)
	}

	c.invalidate("usr-1")
	if _, ok := c.get("usr-1"); ok {
		t.Error("expected cache miss after invalidate by ID")
	}

	c.set(u)
	time.Sleep(70 * time.Millisecond)
	if _, ok := c.get("alice@example.com"); ok {
		t.Error("expected cache miss after TTL expiry")
	}
}

func TestComputeWaterfall(t *testing.T) {
	t.Run("covered by recurring budget only", func(t *testing.T) {
		bCharge, bTok, gDeducts, unabsorbed := computeWaterfall(2.50, 1000, 10.0, []float64{5.0, 5.0})
		if math.Abs(bCharge-2.50) > 1e-9 || bTok != 1000 || gDeducts[0] != 0 || gDeducts[1] != 0 || unabsorbed != 0 {
			t.Fatalf("unexpected: bCharge=%v bTok=%v gDeducts=%v unabsorbed=%v", bCharge, bTok, gDeducts, unabsorbed)
		}
	})

	t.Run("overflows recurring budget into grants earliest-first", func(t *testing.T) {
		bCharge, bTok, gDeducts, unabsorbed := computeWaterfall(10.0, 1000, 2.0, []float64{3.0, 8.0})
		if math.Abs(bCharge-2.0) > 1e-9 {
			t.Errorf("bCharge = %v, want 2.0", bCharge)
		}
		if bTok != 200 {
			t.Errorf("bTok = %d, want 200", bTok)
		}
		if math.Abs(gDeducts[0]-3.0) > 1e-9 || math.Abs(gDeducts[1]-5.0) > 1e-9 {
			t.Errorf("gDeducts = %v, want [3.0, 5.0]", gDeducts)
		}
		if unabsorbed > 1e-9 {
			t.Errorf("unabsorbed = %v, want 0", unabsorbed)
		}
	})

	t.Run("exceeds budget and all grants absorbs remainder on budget", func(t *testing.T) {
		bCharge, bTok, gDeducts, unabsorbed := computeWaterfall(10.0, 1000, 2.0, []float64{3.0})
		// Overflow = 8.0, grantCoverage = 3.0 -> unabsorbedFromGrants = 5.0 -> bCharge = 7.0, grant = 3.0
		if math.Abs(bCharge-7.0) > 1e-9 {
			t.Errorf("bCharge = %v, want 7.0", bCharge)
		}
		if bTok != 700 {
			t.Errorf("bTok = %d, want 700", bTok)
		}
		if math.Abs(gDeducts[0]-3.0) > 1e-9 {
			t.Errorf("gDeducts = %v, want [3.0]", gDeducts)
		}
		if unabsorbed > 1e-9 {
			t.Errorf("unabsorbed = %v, want 0", unabsorbed)
		}
	})
}

func TestUserTTLCache_GenerationPreventsStaleRepopulation(t *testing.T) {
	c := newUserTTLCache(time.Minute)
	genBefore := c.generation()
	c.invalidate("usr-1")
	c.setIfGen(&storage.UserRecord{
		ID:     "usr-1",
		Email:  "alice@example.com",
		Status: storage.StatusActive,
	}, genBefore)
	if _, ok := c.get("usr-1"); ok {
		t.Fatal("stale setIfGen must not repopulate cache after invalidate")
	}

	genAfter := c.generation()
	c.setIfGen(&storage.UserRecord{
		ID:     "usr-1",
		Email:  "alice@example.com",
		Status: storage.StatusActive,
	}, genAfter)
	if _, ok := c.get("usr-1"); !ok {
		t.Fatal("fresh setIfGen should populate cache")
	}
}

func TestShouldDropPartition_RespectsDorisSyncCursor(t *testing.T) {
	cutoff := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	oldDay := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC) // end = 2026-12-06T00:00:00Z
	behind := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	ahead := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)

	// Pure postgres mode (requireDorisSync=false): drop expired partitions even if a stale cursor exists.
	if !shouldDropPartition(oldDay, cutoff, false, nil) {
		t.Error("expected old partition to drop in pure postgres mode with nil cursor")
	}
	if !shouldDropPartition(oldDay, cutoff, false, &behind) {
		t.Error("expected old partition to drop in pure postgres mode regardless of stale doris cursor")
	}

	// Tiered mode (requireDorisSync=true): retain when cursor is nil or behind partition end-of-day.
	if shouldDropPartition(oldDay, cutoff, true, nil) {
		t.Error("must not drop partition in tiered mode before doris sync cursor is initialized")
	}
	if shouldDropPartition(oldDay, cutoff, true, &behind) {
		t.Error("must not drop partition whose end-of-day is after doris sync cursor")
	}

	// Tiered mode with cursor at or past partition end-of-day: safe to drop.
	if !shouldDropPartition(oldDay, cutoff, true, &ahead) {
		t.Error("expected partition to drop once doris sync cursor passed partition end")
	}
}

func TestStripPHIMap(t *testing.T) {
	in := map[string]string{
		"gen_ai.prompt":          "secret",
		"gen_ai.prompt.0.text":   "secret",
		"gen_ai.prompt_0":        "secret",
		"gen_ai.completion":      "secret",
		"gen_ai.completion.role": "secret",
		"gen_ai.completion_0":    "secret",
		"input":                  "secret",
		"input.messages":         "secret",
		"output":                 "secret",
		"output.content":         "secret",
		"prompt":                 "secret",
		"prompt.system":          "secret",
		"prompt_text":            "secret",
		"completion":             "secret",
		"completion.text":        "secret",
		"completion_text":        "secret",
		"http.request_id":        "req-1",
		"input_tokens":           "100",
	}
	got := stripPHIMap(in)
	if len(got) != 2 || got["http.request_id"] != "req-1" || got["input_tokens"] != "100" {
		t.Fatalf("unexpected stripped map: %+v", got)
	}
}

func TestLivePostgresIntegration(t *testing.T) {
	dsn := os.Getenv("CANDELA_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("CANDELA_TEST_POSTGRES_DSN not set")
	}

	ctx := context.Background()
	store, err := New(ctx, Config{
		DSN:            dsn,
		MaxConns:       4,
		RetentionDays:  7,
		IncludeContent: false,
	})
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.Ping(ctx); err != nil {
		t.Fatalf("Ping(): %v", err)
	}

	// SessionStore smoke check
	sess := &storage.Session{
		IDHash:    "test-hash-" + time.Now().Format("150405.000"),
		UserID:    "usr-pg",
		Email:     "pg@example.com",
		Role:      storage.RoleDeveloper,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	if err := store.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	gotSess, err := store.GetSession(ctx, sess.IDHash)
	if err != nil || gotSess.Email != "pg@example.com" {
		t.Fatalf("GetSession: got=%+v err=%v", gotSess, err)
	}
	if err := store.DeleteSession(ctx, sess.IDHash); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
}
