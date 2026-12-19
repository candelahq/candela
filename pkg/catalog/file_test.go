package catalog

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadFile_ValidYAMLIncludingGeminiHelium(t *testing.T) {
	content := `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    display_name: Gemini Helium
    category: fast
    context_window: 1000000
    region: us
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 4.00
    output_per_million: 20.00
    provider_model_id: claude-opus-5-5
    region: global
    enabled: false
`
	path := writeCatalogTestFile(t, "catalog.yaml", content)
	entries, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile(%q): %v", path, err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	helium := entries[0]
	if helium.Provider != "google" || helium.ModelID != "gemini-helium" {
		t.Errorf("entries[0] = %s/%s, want google/gemini-helium", helium.Provider, helium.ModelID)
	}
	if helium.InputPerMillion != 1.50 || helium.OutputPerMillion != 7.50 {
		t.Errorf("entries[0] pricing = (%f, %f), want (1.50, 7.50)", helium.InputPerMillion, helium.OutputPerMillion)
	}
	if !helium.Enabled {
		t.Error("entries[0].Enabled should default to true when omitted")
	}
	if helium.DisplayName != "Gemini Helium" || helium.Region != "us" || helium.ContextWindow != 1000000 {
		t.Errorf("entries[0] metadata mismatch: %+v", helium)
	}

	opus := entries[1]
	if opus.Enabled {
		t.Error("entries[1].Enabled should be false when explicitly set")
	}
	if opus.ProviderModelID != "claude-opus-5-5" || opus.Region != "global" {
		t.Errorf("entries[1] routing mismatch: %+v", opus)
	}
}

func TestParseBytes_AccessControlFieldsYAMLAndJSON(t *testing.T) {
	yamlData := []byte(`models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    allowed_tenants:
      - tenant-alpha
      - tenant-beta
    required_access:
      - group:ml-platform
  - provider: anthropic
    model: claude-opus-5.5
    input_per_million: 4.00
    output_per_million: 20.00
    allowed_tenants: []
  - provider: openai
    model: gpt-4.1
    input_per_million: 2.00
    output_per_million: 8.00
`)

	entries, err := ParseBytes(yamlData, "yaml")
	if err != nil {
		t.Fatalf("ParseBytes(yaml) failed: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}
	if !reflect.DeepEqual(entries[0].AllowedTenants, []string{"tenant-alpha", "tenant-beta"}) {
		t.Errorf("entries[0].AllowedTenants = %v, want [tenant-alpha tenant-beta]", entries[0].AllowedTenants)
	}
	if !reflect.DeepEqual(entries[0].RequiredAccess, []string{"group:ml-platform"}) {
		t.Errorf("entries[0].RequiredAccess = %v, want [group:ml-platform]", entries[0].RequiredAccess)
	}
	if entries[1].AllowedTenants == nil || len(entries[1].AllowedTenants) != 0 {
		t.Errorf("entries[1].AllowedTenants = %#v, want non-nil empty slice", entries[1].AllowedTenants)
	}
	if entries[2].AllowedTenants != nil || entries[2].RequiredAccess != nil {
		t.Errorf("entries[2] omitted access fields should be nil, got AllowedTenants=%#v RequiredAccess=%#v",
			entries[2].AllowedTenants, entries[2].RequiredAccess)
	}

	parsedMeta, err := ParseBytesWithMeta(yamlData, ".yaml")
	if err != nil {
		t.Fatalf("ParseBytesWithMeta(.yaml) failed: %v", err)
	}
	if !parsedMeta[0].HasAllowedTenants || !parsedMeta[0].HasRequiredAccess {
		t.Errorf("parsedMeta[0] presence = (%v, %v), want (true, true)",
			parsedMeta[0].HasAllowedTenants, parsedMeta[0].HasRequiredAccess)
	}
	if !parsedMeta[1].HasAllowedTenants || parsedMeta[1].HasRequiredAccess {
		t.Errorf("parsedMeta[1] presence = (%v, %v), want (true, false)",
			parsedMeta[1].HasAllowedTenants, parsedMeta[1].HasRequiredAccess)
	}
	if parsedMeta[2].HasAllowedTenants || parsedMeta[2].HasRequiredAccess {
		t.Errorf("parsedMeta[2] presence = (%v, %v), want (false, false)",
			parsedMeta[2].HasAllowedTenants, parsedMeta[2].HasRequiredAccess)
	}

	jsonData := []byte(`{
  "models": [
    {
      "provider": "google",
      "model": "gemini-helium",
      "input_per_million": 1.5,
      "output_per_million": 7.5,
      "allowed_tenants": ["tenant-json"],
      "required_access": []
    }
  ]
}`)
	jsonMeta, err := ParseBytesWithMeta(jsonData, ".json")
	if err != nil {
		t.Fatalf("ParseBytesWithMeta(.json) failed: %v", err)
	}
	if !jsonMeta[0].HasAllowedTenants || !jsonMeta[0].HasRequiredAccess {
		t.Errorf("jsonMeta[0] presence = (%v, %v), want (true, true)",
			jsonMeta[0].HasAllowedTenants, jsonMeta[0].HasRequiredAccess)
	}
	if !reflect.DeepEqual(jsonMeta[0].Entry.AllowedTenants, []string{"tenant-json"}) {
		t.Errorf("jsonMeta[0].Entry.AllowedTenants = %v, want [tenant-json]", jsonMeta[0].Entry.AllowedTenants)
	}
	if jsonMeta[0].Entry.RequiredAccess == nil || len(jsonMeta[0].Entry.RequiredAccess) != 0 {
		t.Errorf("jsonMeta[0].Entry.RequiredAccess = %#v, want non-nil empty slice", jsonMeta[0].Entry.RequiredAccess)
	}
}

func TestLoadFile_ValidJSON(t *testing.T) {
	content := `{
  "models": [
    {
      "provider": "google",
      "model": "gemini-helium",
      "input_per_million": 1.5,
      "output_per_million": 7.5
    }
  ]
}`
	path := writeCatalogTestFile(t, "catalog.json", content)
	entries, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile(%q): %v", path, err)
	}
	if len(entries) != 1 || entries[0].ModelID != "gemini-helium" || !entries[0].Enabled {
		t.Fatalf("unexpected JSON entries: %+v", entries)
	}
}

func TestLoadFile_DuplicateDetection(t *testing.T) {
	content := `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
  - provider: google
    model: gemini-helium
    input_per_million: 2.00
    output_per_million: 10.00
`
	path := writeCatalogTestFile(t, "duplicates.yaml", content)
	_, err := LoadFile(path)
	if err == nil {
		t.Fatal("expected error for duplicate model entry, got nil")
	}
	if !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("expected error to mention 'duplicate', got: %v", err)
	}
}

func TestLoadFile_InvalidPrice(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{
			name: "zero input price",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 0
    output_per_million: 7.50
`,
		},
		{
			name: "negative input price",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: -1.0
    output_per_million: 7.50
`,
		},
		{
			name: "negative output price",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: -0.01
`,
		},
		{
			name: "nan input price",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: .nan
    output_per_million: 7.50
`,
		},
		{
			name: "pos inf input price",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: .inf
    output_per_million: 7.50
`,
		},
		{
			name: "neg inf input price",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: -.inf
    output_per_million: 7.50
`,
		},
		{
			name: "nan output price",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: .nan
`,
		},
		{
			name: "pos inf output price",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: .inf
`,
		},
		{
			name: "neg inf output price",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: -.inf
`,
		},
		{
			name: "nan input_per_million_high",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    input_per_million_high: .nan
`,
		},
		{
			name: "pos inf input_per_million_high",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    input_per_million_high: .inf
`,
		},
		{
			name: "neg inf input_per_million_high",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    input_per_million_high: -.inf
`,
		},
		{
			name: "nan output_per_million_high",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    output_per_million_high: .nan
`,
		},
		{
			name: "pos inf output_per_million_high",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    output_per_million_high: .inf
`,
		},
		{
			name: "neg inf output_per_million_high",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    output_per_million_high: -.inf
`,
		},
		{
			name: "nan discount_percent",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    discount_percent: .nan
`,
		},
		{
			name: "pos inf discount_percent",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    discount_percent: .inf
`,
		},
		{
			name: "neg inf discount_percent",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    discount_percent: -.inf
`,
		},
		{
			name: "negative discount_percent",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    discount_percent: -1
`,
		},
		{
			name: "discount_percent above 100",
			content: `models:
  - provider: google
    model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
    discount_percent: 100.1
`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCatalogTestFile(t, "invalid-price.yaml", tc.content)
			if _, err := LoadFile(path); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestLoadFile_MissingFieldsAndErrors(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		content  string
	}{
		{
			name:     "missing provider",
			filename: "no-provider.yaml",
			content: `models:
  - model: gemini-helium
    input_per_million: 1.50
    output_per_million: 7.50
`,
		},
		{
			name:     "missing model",
			filename: "no-model.yaml",
			content: `models:
  - provider: google
    input_per_million: 1.50
    output_per_million: 7.50
`,
		},
		{
			name:     "empty models slice",
			filename: "empty.yaml",
			content:  "models: []\n",
		},
		{
			name:     "unsupported extension",
			filename: "catalog.toml",
			content:  "models = []\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCatalogTestFile(t, tc.filename, tc.content)
			if _, err := LoadFile(path); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func writeCatalogTestFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
