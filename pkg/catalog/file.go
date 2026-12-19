package catalog

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// ParsedEntry wraps a parsed catalog Entry along with field-presence metadata
// so callers (such as declarative seed sync) can distinguish omitted access
// control fields from explicitly empty slices (e.g. allowed_tenants: []).
type ParsedEntry struct {
	Entry             Entry
	HasAllowedTenants bool
	HasRequiredAccess bool
}

// catalogFile is the schema for external catalog files.
// It matches the structure of pkg/costcalc/pricing.yaml so users can
// export and re-import catalog data using the same format.
type catalogFile struct {
	Models []catalogModel `yaml:"models" json:"models"`
}

// catalogModel represents a single model entry in an external catalog file.
type catalogModel struct {
	Provider             string    `yaml:"provider" json:"provider"`
	Model                string    `yaml:"model" json:"model"`
	InputPerMillion      float64   `yaml:"input_per_million" json:"input_per_million"`
	OutputPerMillion     float64   `yaml:"output_per_million" json:"output_per_million"`
	InputPerMillionHigh  float64   `yaml:"input_per_million_high,omitempty" json:"input_per_million_high,omitempty"`
	OutputPerMillionHigh float64   `yaml:"output_per_million_high,omitempty" json:"output_per_million_high,omitempty"`
	TierThresholdTokens  int64     `yaml:"tier_threshold_tokens,omitempty" json:"tier_threshold_tokens,omitempty"`
	DiscountPercent      float64   `yaml:"discount_percent,omitempty" json:"discount_percent,omitempty"`
	Enabled              *bool     `yaml:"enabled,omitempty" json:"enabled,omitempty"` // defaults to true if omitted
	DisplayName          string    `yaml:"display_name,omitempty" json:"display_name,omitempty"`
	Category             string    `yaml:"category,omitempty" json:"category,omitempty"`
	ContextWindow        int64     `yaml:"context_window,omitempty" json:"context_window,omitempty"`
	Aliases              []string  `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	AllowedTenants       *[]string `yaml:"allowed_tenants,omitempty" json:"allowed_tenants,omitempty"`
	RequiredAccess       *[]string `yaml:"required_access,omitempty" json:"required_access,omitempty"`
	ProviderModelID      string    `yaml:"provider_model_id,omitempty" json:"provider_model_id,omitempty"`
	Region               string    `yaml:"region,omitempty" json:"region,omitempty"`
}

// LoadFile reads model entries from an external YAML or JSON file.
// The file format is detected from the extension (.yaml, .yml, .json).
func LoadFile(path string) ([]Entry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading catalog file: %w", err)
	}
	return ParseBytes(data, filepath.Ext(path))
}

// ParseBytes parses model entries from raw YAML or JSON bytes.
// ext specifies the format extension (e.g. ".yaml", ".yml", ".json", or without leading dot).
func ParseBytes(data []byte, ext string) ([]Entry, error) {
	parsed, err := ParseBytesWithMeta(data, ext)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, len(parsed))
	for i, pe := range parsed {
		entries[i] = pe.Entry
	}
	return entries, nil
}

// ParseBytesWithMeta parses model entries from raw YAML or JSON bytes and
// records whether optional access-control fields (allowed_tenants,
// required_access) were explicitly present in each entry.
func ParseBytesWithMeta(data []byte, ext string) ([]ParsedEntry, error) {
	var cf catalogFile
	normExt := strings.ToLower(strings.TrimSpace(ext))
	if normExt != "" && !strings.HasPrefix(normExt, ".") {
		normExt = "." + normExt
	}
	switch normExt {
	case ".yaml", ".yml":
		if err := yaml.Unmarshal(data, &cf); err != nil {
			return nil, fmt.Errorf("parsing YAML catalog file: %w", err)
		}
	case ".json":
		if err := json.Unmarshal(data, &cf); err != nil {
			return nil, fmt.Errorf("parsing JSON catalog file: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported file extension %q (expected .yaml, .yml, or .json)", ext)
	}

	if len(cf.Models) == 0 {
		return nil, fmt.Errorf("catalog file contains no model entries")
	}

	seen := make(map[string]int, len(cf.Models))
	entries := make([]ParsedEntry, 0, len(cf.Models))
	for i, m := range cf.Models {
		if m.Provider == "" || m.Model == "" {
			return nil, fmt.Errorf("catalog file entry %d: provider and model are required", i)
		}
		if !(m.InputPerMillion > 0) || math.IsInf(m.InputPerMillion, 0) ||
			!(m.OutputPerMillion >= 0) || math.IsInf(m.OutputPerMillion, 0) {
			return nil, fmt.Errorf("catalog file entry %d (%s/%s): input price must be finite and > 0 and output price must be finite and >= 0", i, m.Provider, m.Model)
		}
		if !(m.InputPerMillionHigh >= 0) || math.IsInf(m.InputPerMillionHigh, 0) ||
			!(m.OutputPerMillionHigh >= 0) || math.IsInf(m.OutputPerMillionHigh, 0) {
			return nil, fmt.Errorf("catalog file entry %d (%s/%s): high-tier input and output prices must be finite and >= 0", i, m.Provider, m.Model)
		}
		if !(m.DiscountPercent >= 0 && m.DiscountPercent <= 100) || math.IsInf(m.DiscountPercent, 0) {
			return nil, fmt.Errorf("catalog file entry %d (%s/%s): discount_percent must be finite and between 0 and 100", i, m.Provider, m.Model)
		}

		key := m.Provider + "/" + m.Model
		if prevIdx, ok := seen[key]; ok {
			return nil, fmt.Errorf("catalog file entry %d: duplicate model %s (first seen at entry %d)", i, key, prevIdx)
		}
		seen[key] = i

		enabled := true
		if m.Enabled != nil {
			enabled = *m.Enabled
		}

		var (
			allowedTenants    []string
			hasAllowedTenants bool
		)
		if m.AllowedTenants != nil {
			hasAllowedTenants = true
			allowedTenants = slices.Clone(*m.AllowedTenants)
			if allowedTenants == nil {
				allowedTenants = []string{}
			}
		}

		var (
			requiredAccess    []string
			hasRequiredAccess bool
		)
		if m.RequiredAccess != nil {
			hasRequiredAccess = true
			requiredAccess = slices.Clone(*m.RequiredAccess)
			if requiredAccess == nil {
				requiredAccess = []string{}
			}
		}

		e := Entry{
			ModelID:              m.Model,
			Provider:             m.Provider,
			InputPerMillion:      m.InputPerMillion,
			OutputPerMillion:     m.OutputPerMillion,
			InputPerMillionHigh:  m.InputPerMillionHigh,
			OutputPerMillionHigh: m.OutputPerMillionHigh,
			TierThresholdTokens:  m.TierThresholdTokens,
			DiscountPercent:      m.DiscountPercent,
			Enabled:              enabled,
			DisplayName:          m.DisplayName,
			Category:             m.Category,
			ContextWindow:        m.ContextWindow,
			Aliases:              slices.Clone(m.Aliases),
			AllowedTenants:       allowedTenants,
			RequiredAccess:       requiredAccess,
			ProviderModelID:      m.ProviderModelID,
			Region:               m.Region,
		}
		entries = append(entries, ParsedEntry{
			Entry:             e,
			HasAllowedTenants: hasAllowedTenants,
			HasRequiredAccess: hasRequiredAccess,
		})
	}

	return entries, nil
}
