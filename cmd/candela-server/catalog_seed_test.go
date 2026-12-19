package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/candelahq/candela/pkg/catalog"
)

// memCatalogStore is an in-memory writable ModelCatalogStore that records
// the exact order of Update calls for deterministic deadlock-avoidance tests
// and supports injecting per-key Update failures.
type memCatalogStore struct {
	mu          sync.Mutex
	entries     map[string]catalog.Entry
	updateOrder []string
	failOnKey   map[string]error
}

func newMemCatalogStore() *memCatalogStore {
	return &memCatalogStore{
		entries:   make(map[string]catalog.Entry),
		failOnKey: make(map[string]error),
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
		cp := e.Clone()
		out = append(out, *cp)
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
	return e.Clone(), nil
}

func (m *memCatalogStore) Update(_ context.Context, entry catalog.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.key(entry.Provider, entry.ModelID)
	if err, bad := m.failOnKey[k]; bad && err != nil {
		return err
	}
	m.entries[k] = *entry.Clone()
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
	hash1, seeded, attempted, err := syncCatalogSeedFile(ctx, store, seedPath, "")
	if err != nil {
		t.Fatalf("initial syncCatalogSeedFile failed: %v", err)
	}
	if hash1 == "" {
		t.Fatal("expected non-empty SHA-256 hash")
	}
	if seeded != 2 || attempted != 2 {
		t.Fatalf("seeded = %d, attempted = %d, want 2, 2", seeded, attempted)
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

	hash2, seeded2, attempted2, err := syncCatalogSeedFile(ctx, store, seedPath, hash1)
	if err != nil {
		t.Fatalf("no-op syncCatalogSeedFile failed: %v", err)
	}
	if hash2 != hash1 {
		t.Errorf("hash2 = %q, want %q", hash2, hash1)
	}
	if seeded2 != 0 || attempted2 != 0 {
		t.Errorf("seeded2 = %d, attempted2 = %d, want 0, 0 on unchanged hash", seeded2, attempted2)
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

	hash3, seeded3, attempted3, err := syncCatalogSeedFile(ctx, store, seedPath, hash2)
	if err != nil {
		t.Fatalf("re-seed syncCatalogSeedFile failed: %v", err)
	}
	if hash3 == hash2 {
		t.Error("expected new SHA-256 hash after file modification")
	}
	if seeded3 != 3 || attempted3 != 3 {
		t.Errorf("seeded3 = %d, attempted3 = %d, want 3, 3", seeded3, attempted3)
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

func TestSyncCatalogSeedFile_AccessControlPreservationAndExplicitOverride(t *testing.T) {
	ctx := context.Background()
	store := newMemCatalogStore()
	seedPath := filepath.Join(t.TempDir(), "catalog.yaml")

	// Pre-populate store with DB-configured access-control policies (including a disabled model).
	if err := store.Update(ctx, catalog.Entry{
		Provider:         "google",
		ModelID:          "gemini-helium",
		InputPerMillion:  1.00,
		OutputPerMillion: 5.00,
		Enabled:          false,
		AllowedTenants:   []string{"tenant-db-1", "tenant-db-2"},
		RequiredAccess:   []string{"role:db-admin"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(ctx, catalog.Entry{
		Provider:         "anthropic",
		ModelID:          "claude-opus-5.5",
		InputPerMillion:  4.00,
		OutputPerMillion: 20.00,
		Enabled:          true,
		AllowedTenants:   []string{"tenant-legacy"},
		RequiredAccess:   []string{"role:legacy"},
	}); err != nil {
		t.Fatal(err)
	}

	// Pass 1:
	// - gemini-helium omits both allowed_tenants and required_access -> must preserve DB policies.
	// - claude-opus-5.5 explicitly sets allowed_tenants: [] and required_access: ["role:new"] -> must overwrite both.
	seedYAML := `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 4.50
    output_per_million: 22.50
    allowed_tenants: []
    required_access:
      - role:new
`
	if err := os.WriteFile(seedPath, []byte(seedYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	hash1, seeded, _, err := syncCatalogSeedFile(ctx, store, seedPath, "")
	if err != nil {
		t.Fatalf("syncCatalogSeedFile failed: %v", err)
	}
	if seeded != 2 {
		t.Fatalf("seeded = %d, want 2", seeded)
	}

	helium, err := store.Get(ctx, "google", "gemini-helium")
	if err != nil {
		t.Fatal(err)
	}
	if helium.InputPerMillion != 1.50 || !helium.Enabled {
		t.Errorf("expected gemini-helium pricing/enabled updated, got %+v", helium)
	}
	if !reflect.DeepEqual(helium.AllowedTenants, []string{"tenant-db-1", "tenant-db-2"}) {
		t.Errorf("gemini-helium AllowedTenants = %v, want preserved [tenant-db-1 tenant-db-2]", helium.AllowedTenants)
	}
	if !reflect.DeepEqual(helium.RequiredAccess, []string{"role:db-admin"}) {
		t.Errorf("gemini-helium RequiredAccess = %v, want preserved [role:db-admin]", helium.RequiredAccess)
	}

	opus, err := store.Get(ctx, "anthropic", "claude-opus-5.5")
	if err != nil {
		t.Fatal(err)
	}
	if len(opus.AllowedTenants) != 0 {
		t.Errorf("claude-opus-5.5 AllowedTenants = %v, want empty slice from explicit []", opus.AllowedTenants)
	}
	if !reflect.DeepEqual(opus.RequiredAccess, []string{"role:new"}) {
		t.Errorf("claude-opus-5.5 RequiredAccess = %v, want [role:new]", opus.RequiredAccess)
	}

	// Pass 2: explicitly set allowed_tenants on gemini-helium while keeping required_access omitted.
	seedYAML2 := `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    allowed_tenants:
      - tenant-gitops
`
	if err := os.WriteFile(seedPath, []byte(seedYAML2), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := syncCatalogSeedFile(ctx, store, seedPath, hash1); err != nil {
		t.Fatalf("second syncCatalogSeedFile failed: %v", err)
	}
	helium2, err := store.Get(ctx, "google", "gemini-helium")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(helium2.AllowedTenants, []string{"tenant-gitops"}) {
		t.Errorf("gemini-helium AllowedTenants = %v, want [tenant-gitops]", helium2.AllowedTenants)
	}
	if !reflect.DeepEqual(helium2.RequiredAccess, []string{"role:db-admin"}) {
		t.Errorf("gemini-helium RequiredAccess = %v, want preserved [role:db-admin]", helium2.RequiredAccess)
	}
}

func TestReconcileAndRefreshCatalog_PartialFailureInvalidatesLastSeedHash(t *testing.T) {
	ctx := context.Background()
	store := newMemCatalogStore()
	seedPath := filepath.Join(t.TempDir(), "catalog.yaml")

	fileA := `models:
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 4.00
    output_per_million: 20.00
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
`
	if err := os.WriteFile(seedPath, []byte(fileA), 0o644); err != nil {
		t.Fatal(err)
	}

	var refreshed []catalog.Entry
	lastHash := reconcileAndRefreshCatalog(ctx, store, seedPath, "", func(entries []catalog.Entry) {
		refreshed = entries
	})
	if lastHash == "" {
		t.Fatal("expected non-empty lastHash after clean initial seed")
	}
	if len(refreshed) != 2 {
		t.Fatalf("len(refreshed) = %d, want 2", len(refreshed))
	}

	// Pre-write failure (seeded == 0 && err != nil): invalid YAML must NOT clobber lastHash.
	if err := os.WriteFile(seedPath, []byte("models: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	afterZeroWriteFail := reconcileAndRefreshCatalog(ctx, store, seedPath, lastHash, nil)
	if afterZeroWriteFail != lastHash {
		t.Fatalf("pre-write failure changed lastHash: got %q, want preserved %q", afterZeroWriteFail, lastHash)
	}

	// Partial write failure (seeded > 0 && err != nil):
	// Sorted order is anthropic/claude-opus-5.5 (succeeds, mutating price to 9.00)
	// followed by google/gemini-helium (fails).
	fileB := `models:
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 9.00
    output_per_million: 45.00
  - provider: google
    model: gemini-helium
    input_per_million: 2.50
    output_per_million: 12.50
`
	if err := os.WriteFile(seedPath, []byte(fileB), 0o644); err != nil {
		t.Fatal(err)
	}
	store.failOnKey["google/gemini-helium"] = errors.New("simulated transient db error")

	afterPartialFail := reconcileAndRefreshCatalog(ctx, store, seedPath, lastHash, nil)
	if afterPartialFail != "" {
		t.Fatalf("expected lastSeedHash invalidated to empty string after partial failure, got %q", afterPartialFail)
	}

	opusDirty, err := store.Get(ctx, "anthropic", "claude-opus-5.5")
	if err != nil {
		t.Fatal(err)
	}
	if opusDirty.InputPerMillion != 9.00 {
		t.Fatalf("expected partial write to have updated claude-opus-5.5 to 9.00, got %f", opusDirty.InputPerMillion)
	}

	// Clear transient failure and roll file back to fileA: because lastSeedHash was
	// invalidated, fileA MUST re-apply and restore claude-opus-5.5 back to 4.00.
	delete(store.failOnKey, "google/gemini-helium")
	if err := os.WriteFile(seedPath, []byte(fileA), 0o644); err != nil {
		t.Fatal(err)
	}

	recoveredHash := reconcileAndRefreshCatalog(ctx, store, seedPath, afterPartialFail, func(entries []catalog.Entry) {
		refreshed = entries
	})
	if recoveredHash != lastHash {
		t.Errorf("recoveredHash = %q, want %q", recoveredHash, lastHash)
	}

	opusRestored, err := store.Get(ctx, "anthropic", "claude-opus-5.5")
	if err != nil {
		t.Fatal(err)
	}
	if opusRestored.InputPerMillion != 4.00 {
		t.Errorf("rollback after partial failure did not re-apply: claude-opus-5.5 InputPerMillion = %f, want 4.00",
			opusRestored.InputPerMillion)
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

	if _, seeded, _, err := syncCatalogSeedFile(ctx, store, seedPath, ""); err != nil {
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

func TestNextSeedHash(t *testing.T) {
	tests := []struct {
		name      string
		prevHash  string
		newHash   string
		attempted int
		err       error
		want      string
	}{
		{
			name:      "success records new hash",
			prevHash:  "prev",
			newHash:   "new",
			attempted: 2,
			err:       nil,
			want:      "new",
		},
		{
			name:      "pre-write failure preserves prevHash",
			prevHash:  "prev",
			newHash:   "new",
			attempted: 0,
			err:       errors.New("parse error"),
			want:      "prev",
		},
		{
			name:      "first write attempt failure clears hash",
			prevHash:  "prev",
			newHash:   "new",
			attempted: 1,
			err:       errors.New("timeout after possible commit"),
			want:      "",
		},
		{
			name:      "subsequent write failure clears hash",
			prevHash:  "prev",
			newHash:   "new",
			attempted: 3,
			err:       errors.New("db error"),
			want:      "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := nextSeedHash(tc.prevHash, tc.newHash, tc.attempted, tc.err)
			if got != tc.want {
				t.Errorf("nextSeedHash(%q, %q, %d, %v) = %q, want %q",
					tc.prevHash, tc.newHash, tc.attempted, tc.err, got, tc.want)
			}
		})
	}
}

func TestReconcileAndRefreshCatalog_FirstWriteAttemptFailureClearsLastSeedHash(t *testing.T) {
	ctx := context.Background()
	store := newMemCatalogStore()
	seedPath := filepath.Join(t.TempDir(), "catalog.yaml")

	fileA := `models:
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 4.00
    output_per_million: 20.00
`
	if err := os.WriteFile(seedPath, []byte(fileA), 0o644); err != nil {
		t.Fatal(err)
	}

	initialHash := reconcileAndRefreshCatalog(ctx, store, seedPath, "", nil)
	if initialHash == "" {
		t.Fatal("expected non-empty initialHash")
	}

	fileB := `models:
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 9.00
    output_per_million: 45.00
`
	if err := os.WriteFile(seedPath, []byte(fileB), 0o644); err != nil {
		t.Fatal(err)
	}
	store.failOnKey["anthropic/claude-opus-5.5"] = errors.New("ambiguous commit timeout")

	// Verify syncCatalogSeedFile reports seeded == 0 and attempted == 1.
	_, seeded, attempted, err := syncCatalogSeedFile(ctx, store, seedPath, initialHash)
	if err == nil {
		t.Fatal("expected error when first update fails")
	}
	if seeded != 0 || attempted != 1 {
		t.Fatalf("got seeded=%d attempted=%d, want seeded=0 attempted=1", seeded, attempted)
	}

	// Verify reconcileAndRefreshCatalog clears lastSeedHash to "".
	afterFail := reconcileAndRefreshCatalog(ctx, store, seedPath, initialHash, nil)
	if afterFail != "" {
		t.Fatalf("expected lastSeedHash cleared to empty string after first write attempt failure, got %q", afterFail)
	}
}

type policyCall struct {
	entry                  catalog.Entry
	preserveAllowedTenants bool
	preserveRequiredAccess bool
}

type fakePolicyPreservingStore struct {
	*memCatalogStore
	listCalls   int
	updateCalls int
	policyCalls []policyCall
}

func (f *fakePolicyPreservingStore) List(ctx context.Context, includeDisabled bool) ([]catalog.Entry, error) {
	f.listCalls++
	return f.memCatalogStore.List(ctx, includeDisabled)
}

func (f *fakePolicyPreservingStore) Update(ctx context.Context, entry catalog.Entry) error {
	f.updateCalls++
	return f.memCatalogStore.Update(ctx, entry)
}

func (f *fakePolicyPreservingStore) UpdatePreservingPolicy(ctx context.Context, entry catalog.Entry, preserveAllowedTenants, preserveRequiredAccess bool) error {
	f.policyCalls = append(f.policyCalls, policyCall{
		entry:                  *entry.Clone(),
		preserveAllowedTenants: preserveAllowedTenants,
		preserveRequiredAccess: preserveRequiredAccess,
	})
	return f.memCatalogStore.Update(ctx, entry)
}

func TestSyncCatalogSeedFile_UsesPolicyPreservingStoreWithoutList(t *testing.T) {
	ctx := context.Background()
	store := &fakePolicyPreservingStore{memCatalogStore: newMemCatalogStore()}
	seedPath := filepath.Join(t.TempDir(), "catalog.yaml")

	seedYAML := `models:
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 4.00
    output_per_million: 20.00
  - provider: google
    model: gemini-4-carbon
    input_per_million: 4.00
    output_per_million: 20.00
    allowed_tenants: []
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    allowed_tenants:
      - tenant-a
    required_access:
      - role:admin
  - provider: openai
    model: gpt-4.1
    input_per_million: 2.00
    output_per_million: 8.00
    required_access: []
`
	if err := os.WriteFile(seedPath, []byte(seedYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	_, seeded, attempted, err := syncCatalogSeedFile(ctx, store, seedPath, "")
	if err != nil {
		t.Fatalf("syncCatalogSeedFile failed: %v", err)
	}
	if seeded != 4 || attempted != 4 {
		t.Fatalf("seeded = %d, attempted = %d, want 4, 4", seeded, attempted)
	}
	if store.listCalls != 0 {
		t.Errorf("expected List not to be called for PolicyPreservingStore, got %d calls", store.listCalls)
	}
	if store.updateCalls != 0 {
		t.Errorf("expected Update not to be called for PolicyPreservingStore, got %d calls", store.updateCalls)
	}

	type wantFlag struct {
		key                    string
		preserveAllowedTenants bool
		preserveRequiredAccess bool
		allowedTenants         []string
		requiredAccess         []string
	}
	want := []wantFlag{
		{
			key:                    "anthropic/claude-opus-5.5",
			preserveAllowedTenants: true,
			preserveRequiredAccess: true,
			allowedTenants:         nil,
			requiredAccess:         nil,
		},
		{
			key:                    "google/gemini-4-carbon",
			preserveAllowedTenants: false,
			preserveRequiredAccess: true,
			allowedTenants:         []string{},
			requiredAccess:         nil,
		},
		{
			key:                    "google/gemini-helium",
			preserveAllowedTenants: false,
			preserveRequiredAccess: false,
			allowedTenants:         []string{"tenant-a"},
			requiredAccess:         []string{"role:admin"},
		},
		{
			key:                    "openai/gpt-4.1",
			preserveAllowedTenants: true,
			preserveRequiredAccess: false,
			allowedTenants:         nil,
			requiredAccess:         []string{},
		},
	}

	if len(store.policyCalls) != len(want) {
		t.Fatalf("len(policyCalls) = %d, want %d", len(store.policyCalls), len(want))
	}
	for i, w := range want {
		got := store.policyCalls[i]
		gotKey := got.entry.Provider + "/" + got.entry.ModelID
		if gotKey != w.key {
			t.Errorf("call[%d] key = %q, want %q", i, gotKey, w.key)
		}
		if got.preserveAllowedTenants != w.preserveAllowedTenants || got.preserveRequiredAccess != w.preserveRequiredAccess {
			t.Errorf("call[%d] (%s) preserve = (%v, %v), want (%v, %v)",
				i, gotKey,
				got.preserveAllowedTenants, got.preserveRequiredAccess,
				w.preserveAllowedTenants, w.preserveRequiredAccess)
		}
		if !reflect.DeepEqual(got.entry.AllowedTenants, w.allowedTenants) {
			t.Errorf("call[%d] (%s) AllowedTenants = %#v, want %#v", i, gotKey, got.entry.AllowedTenants, w.allowedTenants)
		}
		if !reflect.DeepEqual(got.entry.RequiredAccess, w.requiredAccess) {
			t.Errorf("call[%d] (%s) RequiredAccess = %#v, want %#v", i, gotKey, got.entry.RequiredAccess, w.requiredAccess)
		}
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
