package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/candelahq/candela/pkg/catalog"
)

// memCatalogStore is an in-memory writable ModelCatalogStore that records
// the exact order of Update calls for deterministic deadlock-avoidance tests.
type memCatalogStore struct {
	mu          sync.Mutex
	entries     map[string]catalog.Entry
	updateOrder []string
}

func newMemCatalogStore() *memCatalogStore {
	return &memCatalogStore{
		entries: make(map[string]catalog.Entry),
	}
}

func (m *memCatalogStore) key(provider, modelID string) string {
	return provider + "/" + modelID
}

func (m *memCatalogStore) List(_ context.Context, includeDisabled bool) ([]catalog.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]catalog.Entry, 0, len(m.entries))
	for _, e := range m.entries {
		if !includeDisabled && !e.Enabled {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func (m *memCatalogStore) Get(_ context.Context, provider, modelID string) (*catalog.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[m.key(provider, modelID)]
	if !ok {
		return nil, catalog.ErrNotFound
	}
	cp := e
	return &cp, nil
}

func (m *memCatalogStore) Update(_ context.Context, entry catalog.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.key(entry.Provider, entry.ModelID)
	m.entries[k] = entry
	m.updateOrder = append(m.updateOrder, k)
	return nil
}

func (m *memCatalogStore) Delete(_ context.Context, provider, modelID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.key(provider, modelID)
	if _, ok := m.entries[k]; !ok {
		return catalog.ErrNotFound
	}
	delete(m.entries, k)
	return nil
}

func (m *memCatalogStore) Source() string { return "memory" }
func (m *memCatalogStore) Writable() bool { return true }

func TestSyncCatalogSeedFile_InitialNoOpAndReseedOnModify(t *testing.T) {
	ctx := context.Background()
	store := newMemCatalogStore()
	seedPath := filepath.Join(t.TempDir(), "catalog.yaml")

	initialYAML := `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 4.00
    output_per_million: 20.00
`
	if err := os.WriteFile(seedPath, []byte(initialYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Initial seed on empty store.
	hash1, seeded, err := syncCatalogSeedFile(ctx, store, seedPath, "")
	if err != nil {
		t.Fatalf("initial syncCatalogSeedFile failed: %v", err)
	}
	if hash1 == "" {
		t.Fatal("expected non-empty SHA-256 hash")
	}
	if seeded != 2 {
		t.Fatalf("seeded = %d, want 2", seeded)
	}

	helium, err := store.Get(ctx, "google", "gemini-helium")
	if err != nil {
		t.Fatalf("expected google/gemini-helium in store: %v", err)
	}
	if helium.InputPerMillion != 1.50 || helium.OutputPerMillion != 7.50 || !helium.Enabled {
		t.Errorf("unexpected gemini-helium entry: %+v", helium)
	}

	// 2. Simulate an in-store runtime edit; unchanged file hash must be a no-op.
	edited := *helium
	edited.InputPerMillion = 9.99
	if err := store.Update(ctx, edited); err != nil {
		t.Fatal(err)
	}
	updatesBeforeNoOp := len(store.updateOrder)

	hash2, seeded2, err := syncCatalogSeedFile(ctx, store, seedPath, hash1)
	if err != nil {
		t.Fatalf("no-op syncCatalogSeedFile failed: %v", err)
	}
	if hash2 != hash1 {
		t.Errorf("hash2 = %q, want %q", hash2, hash1)
	}
	if seeded2 != 0 {
		t.Errorf("seeded2 = %d, want 0 on unchanged hash", seeded2)
	}
	if len(store.updateOrder) != updatesBeforeNoOp {
		t.Errorf("expected no store.Update calls when file hash is unchanged")
	}
	afterNoOp, err := store.Get(ctx, "google", "gemini-helium")
	if err != nil {
		t.Fatal(err)
	}
	if afterNoOp.InputPerMillion != 9.99 {
		t.Errorf("in-store edit was overwritten on unchanged file hash: got %f, want 9.99", afterNoOp.InputPerMillion)
	}

	// 3. Modify the file: hash changes, updated and newly added models are re-seeded.
	updatedYAML := `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 4.00
    output_per_million: 20.00
  - provider: google
    model: gemini-4-neon
    input_per_million: 3.00
    output_per_million: 15.00
`
	if err := os.WriteFile(seedPath, []byte(updatedYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	hash3, seeded3, err := syncCatalogSeedFile(ctx, store, seedPath, hash2)
	if err != nil {
		t.Fatalf("re-seed syncCatalogSeedFile failed: %v", err)
	}
	if hash3 == hash2 {
		t.Error("expected new SHA-256 hash after file modification")
	}
	if seeded3 != 3 {
		t.Errorf("seeded3 = %d, want 3", seeded3)
	}

	reseededHelium, err := store.Get(ctx, "google", "gemini-helium")
	if err != nil {
		t.Fatal(err)
	}
	if reseededHelium.InputPerMillion != 1.50 {
		t.Errorf("expected gemini-helium price restored to 1.50 after file change, got %f", reseededHelium.InputPerMillion)
	}
	if _, err := store.Get(ctx, "google", "gemini-4-neon"); err != nil {
		t.Errorf("expected newly added google/gemini-4-neon in store: %v", err)
	}
}

func TestSyncCatalogSeedFile_DeterministicSortOrder(t *testing.T) {
	ctx := context.Background()
	store := newMemCatalogStore()
	seedPath := filepath.Join(t.TempDir(), "unsorted.yaml")

	// Intentionally reverse/scrambled order across providers and models.
	unsortedYAML := `models:
  - provider: openai
    model: gpt-4.1
    input_per_million: 2.00
    output_per_million: 8.00
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
  - provider: anthropic
    model: claude-sonnet-5.5
    input_per_million: 2.00
    output_per_million: 10.00
  - provider: google
    model: gemini-4-carbon
    input_per_million: 4.00
    output_per_million: 20.00
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 4.00
    output_per_million: 20.00
`
	if err := os.WriteFile(seedPath, []byte(unsortedYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, seeded, err := syncCatalogSeedFile(ctx, store, seedPath, ""); err != nil {
		t.Fatalf("syncCatalogSeedFile failed: %v", err)
	} else if seeded != 5 {
		t.Fatalf("seeded = %d, want 5", seeded)
	}

	wantOrder := []string{
		"anthropic/claude-opus-5.5",
		"anthropic/claude-sonnet-5.5",
		"google/gemini-4-carbon",
		"google/gemini-helium",
		"openai/gpt-4.1",
	}
	if !reflect.DeepEqual(store.updateOrder, wantOrder) {
		t.Errorf("updateOrder = %v, want %v", store.updateOrder, wantOrder)
	}
}

func TestParseConfig_CatalogSeedFileYAMLAndEnvOverride(t *testing.T) {
	t.Setenv("CANDELA_CATALOG_SEED_FILE", "")
	cfg, err := parseConfig([]byte("catalog:\n  backend: postgres\n  seed_file: /etc/candela/catalog.yaml\n"))
	if err != nil {
		t.Fatalf("parseConfig YAML failed: %v", err)
	}
	if cfg.Catalog.SeedFile != "/etc/candela/catalog.yaml" {
		t.Errorf("Catalog.SeedFile = %q, want /etc/candela/catalog.yaml", cfg.Catalog.SeedFile)
	}

	t.Setenv("CANDELA_CATALOG_SEED_FILE", "  /var/run/candela/override.yaml  ")
	cfgEnv, err := parseConfig([]byte("catalog:\n  backend: postgres\n  seed_file: /etc/candela/catalog.yaml\n"))
	if err != nil {
		t.Fatalf("parseConfig env override failed: %v", err)
	}
	if cfgEnv.Catalog.SeedFile != "/var/run/candela/override.yaml" {
		t.Errorf("Catalog.SeedFile with env = %q, want /var/run/candela/override.yaml", cfgEnv.Catalog.SeedFile)
	}
}
