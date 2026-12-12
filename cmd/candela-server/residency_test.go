package main

import (
	"context"
	"strings"
	"testing"

	"github.com/candelahq/candela/pkg/catalog"
	"github.com/candelahq/candela/pkg/proxy"
	"golang.org/x/oauth2"
)

type mockCatalogStore struct {
	entries map[string]catalog.Entry
}

func (m *mockCatalogStore) List(_ context.Context, _ bool) ([]catalog.Entry, error) {
	return nil, nil
}

func (m *mockCatalogStore) Get(_ context.Context, provider, modelID string) (*catalog.Entry, error) {
	e, ok := m.entries[provider+"/"+modelID]
	if !ok {
		return nil, catalog.ErrNotFound
	}
	return &e, nil
}

func (m *mockCatalogStore) Update(_ context.Context, _ catalog.Entry) error {
	return catalog.ErrReadOnly
}
func (m *mockCatalogStore) Delete(_ context.Context, _, _ string) error { return catalog.ErrReadOnly }
func (m *mockCatalogStore) Source() string                              { return "mock" }
func (m *mockCatalogStore) Writable() bool                              { return false }

func findProvider(t *testing.T, providers []proxy.Provider, name string) proxy.Provider {
	t.Helper()
	for _, p := range providers {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("provider %q not found", name)
	return proxy.Provider{}
}

func TestConfigureGeminiProviders_USRegionsAndNoGlobal(t *testing.T) {
	tokSrc := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "adc-token"})

	tests := []struct {
		name        string
		region      string
		wantHostURL string
		wantLocPart string
	}{
		{
			name:        "us-central1 regional endpoint",
			region:      "us-central1",
			wantHostURL: "https://us-central1-aiplatform.googleapis.com",
			wantLocPart: "/locations/us-central1/",
		},
		{
			name:        "us multi-region REP endpoint",
			region:      "us",
			wantHostURL: "https://aiplatform.us.rep.googleapis.com",
			wantLocPart: "/locations/us/",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			providers := proxy.DefaultProviders()
			configureGeminiProviders(providers, VertexAIConfig{
				ProjectID: "azra-platform-prj",
				Region:    tc.region,
			}, tokSrc)

			for _, name := range []string{"gemini-oai", "google", "gemini-vertex"} {
				p := findProvider(t, providers, name)
				if p.UpstreamURL != tc.wantHostURL {
					t.Errorf("%s UpstreamURL = %q, want %q", name, p.UpstreamURL, tc.wantHostURL)
				}
				if p.UpstreamURL == "https://aiplatform.googleapis.com" {
					t.Errorf("%s UpstreamURL must not be global endpoint", name)
				}
				if p.TokenSource == nil {
					t.Errorf("%s expected TokenSource to be wired", name)
				}
				if p.PathRewriter == nil {
					t.Fatalf("%s expected PathRewriter to be wired", name)
				}

				gotPath := p.PathRewriter.RewritePath("gemini-2.5-pro", false)
				if !strings.Contains(gotPath, tc.wantLocPart) {
					t.Errorf("%s RewritePath = %q, want substring %q", name, gotPath, tc.wantLocPart)
				}
				if strings.Contains(gotPath, "locations/global") {
					t.Errorf("%s RewritePath must not contain locations/global: %q", name, gotPath)
				}

				if apr, ok := p.PathRewriter.(proxy.ActionPathRewriter); ok {
					actionPath := apr.RewritePathForRequest("/v1beta/models/gemini-2.5-flash:streamGenerateContent", "gemini-2.5-flash", true)
					if !strings.Contains(actionPath, tc.wantLocPart) || strings.Contains(actionPath, "locations/global") {
						t.Errorf("%s RewritePathForRequest = %q, want %q without locations/global", name, actionPath, tc.wantLocPart)
					}
				}
			}
		})
	}
}

func TestConfigureGeminiProviders_OverridesAndStrictResidency(t *testing.T) {
	t.Run("provider_overrides honored when strict_residency is false", func(t *testing.T) {
		providers := proxy.DefaultProviders()
		configureGeminiProviders(providers, VertexAIConfig{
			ProjectID:       "azra-platform-prj",
			Region:          "us-central1",
			StrictResidency: false,
			ProviderOverrides: map[string]ProviderOverride{
				"gemini-oai": {Region: "us"},
				"google":     {Region: "us-east4", Endpoint: "https://custom-vertex.example.com"},
			},
		}, nil)

		oai := findProvider(t, providers, "gemini-oai")
		if oai.UpstreamURL != "https://aiplatform.us.rep.googleapis.com" {
			t.Errorf("gemini-oai UpstreamURL = %q, want https://aiplatform.us.rep.googleapis.com", oai.UpstreamURL)
		}
		if path := oai.PathRewriter.RewritePath("gemini-2.5-pro", false); !strings.Contains(path, "/locations/us/") {
			t.Errorf("gemini-oai path = %q, want /locations/us/", path)
		}

		goog := findProvider(t, providers, "google")
		if goog.UpstreamURL != "https://custom-vertex.example.com" {
			t.Errorf("google UpstreamURL = %q, want custom endpoint", goog.UpstreamURL)
		}
		if path := goog.PathRewriter.RewritePath("gemini-2.5-pro", false); !strings.Contains(path, "/locations/us-east4/") {
			t.Errorf("google path = %q, want /locations/us-east4/", path)
		}

		gv := findProvider(t, providers, "gemini-vertex")
		if gv.UpstreamURL != "https://us-central1-aiplatform.googleapis.com" {
			t.Errorf("gemini-vertex UpstreamURL = %q, want default us-central1", gv.UpstreamURL)
		}
	})

	t.Run("strict_residency clamps global overrides to configured US region", func(t *testing.T) {
		providers := proxy.DefaultProviders()
		configureGeminiProviders(providers, VertexAIConfig{
			ProjectID:       "azra-platform-prj",
			Region:          "us",
			StrictResidency: true,
			ProviderOverrides: map[string]ProviderOverride{
				"gemini-oai":    {Region: "global"},
				"google":        {Region: "global", Endpoint: "https://aiplatform.googleapis.com"},
				"gemini-vertex": {Region: "us-central1"},
			},
		}, nil)

		oai := findProvider(t, providers, "gemini-oai")
		if oai.UpstreamURL != "https://aiplatform.us.rep.googleapis.com" {
			t.Errorf("gemini-oai UpstreamURL = %q, want US REP URL", oai.UpstreamURL)
		}
		if path := oai.PathRewriter.RewritePath("gemini-2.5-pro", false); !strings.Contains(path, "/locations/us/") {
			t.Errorf("gemini-oai path = %q, want /locations/us/", path)
		}

		goog := findProvider(t, providers, "google")
		if goog.UpstreamURL != "https://aiplatform.us.rep.googleapis.com" {
			t.Errorf("google UpstreamURL = %q, want US REP URL (global endpoint override must be ignored)", goog.UpstreamURL)
		}
		if path := goog.PathRewriter.RewritePath("gemini-2.5-pro", false); !strings.Contains(path, "/locations/us/") {
			t.Errorf("google path = %q, want /locations/us/", path)
		}

		gv := findProvider(t, providers, "gemini-vertex")
		if gv.UpstreamURL != "https://us-central1-aiplatform.googleapis.com" {
			t.Errorf("gemini-vertex UpstreamURL = %q, want regional us-central1 override", gv.UpstreamURL)
		}
	})
}

func TestResolveAnthropicCatalogModel_StrictResidencyClampsGlobal(t *testing.T) {
	store := &mockCatalogStore{
		entries: map[string]catalog.Entry{
			"anthropic/claude-opus-4.7": {
				Provider:        "anthropic",
				ModelID:         "claude-opus-4.7",
				ProviderModelID: "claude-opus-4-7",
				Region:          "global",
			},
			"anthropic/claude-sonnet-4": {
				Provider:        "anthropic",
				ModelID:         "claude-sonnet-4",
				ProviderModelID: "claude-sonnet-4",
				Region:          "us-east5",
			},
		},
	}

	strictRewriter := &proxy.VertexAIPathRewriter{
		ProjectID: "azra-proj",
		Region:    "us-central1",
		ModelResolver: func(model string) (string, string) {
			return resolveAnthropicCatalogModel(context.Background(), store, model, "us-central1", true)
		},
	}
	gotStrictGlobal := strictRewriter.RewritePath("claude-opus-4.7", false)
	if !strings.Contains(gotStrictGlobal, "/locations/us-central1/") {
		t.Errorf("strict residency path = %q, want /locations/us-central1/", gotStrictGlobal)
	}
	if strings.Contains(gotStrictGlobal, "locations/global") {
		t.Errorf("strict residency path must not contain locations/global: %q", gotStrictGlobal)
	}

	// Non-global catalog region override still respected under strict residency.
	gotStrictRegional := strictRewriter.RewritePath("claude-sonnet-4", false)
	if !strings.Contains(gotStrictRegional, "/locations/us-east5/") {
		t.Errorf("strict residency regional catalog path = %q, want /locations/us-east5/", gotStrictRegional)
	}

	// Without strict residency, catalog "global" passes through as before.
	permissiveRewriter := &proxy.VertexAIPathRewriter{
		ProjectID: "azra-proj",
		Region:    "us-central1",
		ModelResolver: func(model string) (string, string) {
			return resolveAnthropicCatalogModel(context.Background(), store, model, "us-central1", false)
		},
	}
	gotPermissive := permissiveRewriter.RewritePath("claude-opus-4.7", false)
	if !strings.Contains(gotPermissive, "/locations/global/") {
		t.Errorf("non-strict residency path = %q, want /locations/global/", gotPermissive)
	}
}

func TestParseConfig_ResidencyFlexAndTaskBudgetFields(t *testing.T) {
	t.Setenv("CANDELA_VERTEX_STRICT_RESIDENCY", "")
	t.Setenv("CANDELA_FLEX_PAYGO_SERVICE_ACCOUNTS", "")
	t.Setenv("CANDELA_FLEX_PAYGO_ALLOW_GLOBAL", "")
	t.Setenv("CANDELA_TASK_BUDGET_ALLOWED_SERVICE_ACCOUNTS", "")
	t.Setenv("CANDELA_VERTEX_REGION", "")

	yamlCfg := []byte(`
proxy:
  vertex_ai:
    project_id: "azra-proj"
    region: "us"
    strict_residency: true
    flex_paygo_allow_global: true
    flex_paygo_service_accounts:
      - "wiki-worker@azra.iam.gserviceaccount.com"
auth:
  allowed_service_accounts:
    - "forwarder@azra.iam.gserviceaccount.com"
  task_budget_allowed_service_accounts:
    - "factory-worker@azra.iam.gserviceaccount.com"
`)

	cfg, err := parseConfig(yamlCfg)
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}
	if cfg.Proxy.VertexAI.Region != "us" {
		t.Errorf("Region = %q, want us", cfg.Proxy.VertexAI.Region)
	}
	if !cfg.Proxy.VertexAI.StrictResidency {
		t.Error("StrictResidency = false, want true")
	}
	if !cfg.Proxy.VertexAI.FlexPayGoAllowGlobal {
		t.Error("FlexPayGoAllowGlobal = false, want true")
	}
	if len(cfg.Proxy.VertexAI.FlexPayGoServiceAccounts) != 1 || cfg.Proxy.VertexAI.FlexPayGoServiceAccounts[0] != "wiki-worker@azra.iam.gserviceaccount.com" {
		t.Errorf("FlexPayGoServiceAccounts = %v", cfg.Proxy.VertexAI.FlexPayGoServiceAccounts)
	}
	if len(cfg.Auth.TaskBudgetAllowedServiceAccounts) != 1 || cfg.Auth.TaskBudgetAllowedServiceAccounts[0] != "factory-worker@azra.iam.gserviceaccount.com" {
		t.Errorf("TaskBudgetAllowedServiceAccounts = %v", cfg.Auth.TaskBudgetAllowedServiceAccounts)
	}

	// Verify environment variable overrides append/apply cleanly.
	t.Setenv("CANDELA_VERTEX_STRICT_RESIDENCY", "true")
	t.Setenv("CANDELA_FLEX_PAYGO_ALLOW_GLOBAL", "true")
	t.Setenv("CANDELA_FLEX_PAYGO_SERVICE_ACCOUNTS", "wiki-a@azra.iam.gserviceaccount.com, wiki-b@azra.iam.gserviceaccount.com")
	t.Setenv("CANDELA_TASK_BUDGET_ALLOWED_SERVICE_ACCOUNTS", "factory-a@azra.iam.gserviceaccount.com")

	envCfg, err := parseConfig(nil)
	if err != nil {
		t.Fatalf("parseConfig(nil) with env failed: %v", err)
	}
	if !envCfg.Proxy.VertexAI.StrictResidency || !envCfg.Proxy.VertexAI.FlexPayGoAllowGlobal {
		t.Errorf("env bool overrides failed: strict=%v flexGlobal=%v", envCfg.Proxy.VertexAI.StrictResidency, envCfg.Proxy.VertexAI.FlexPayGoAllowGlobal)
	}
	if len(envCfg.Proxy.VertexAI.FlexPayGoServiceAccounts) != 2 {
		t.Errorf("FlexPayGoServiceAccounts env = %v, want 2 items", envCfg.Proxy.VertexAI.FlexPayGoServiceAccounts)
	}
	if len(envCfg.Auth.TaskBudgetAllowedServiceAccounts) != 1 || envCfg.Auth.TaskBudgetAllowedServiceAccounts[0] != "factory-a@azra.iam.gserviceaccount.com" {
		t.Errorf("TaskBudgetAllowedServiceAccounts env = %v", envCfg.Auth.TaskBudgetAllowedServiceAccounts)
	}
}

func TestConfigureMistralAndMaaS_StrictResidency(t *testing.T) {
	tokSrc := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "adc-token"})

	t.Run("strict_residency clamps global MaaS and Mistral overrides", func(t *testing.T) {
		providers := proxy.DefaultProviders()
		vcfg := VertexAIConfig{
			ProjectID:       "example-proj",
			Region:          "us",
			StrictResidency: true,
			ProviderOverrides: map[string]ProviderOverride{
				"mistral": {
					Region:   "global",
					Endpoint: "https://aiplatform.googleapis.com",
				},
				"xai": {
					Region:   "global",
					Endpoint: "https://aiplatform.googleapis.com",
				},
			},
		}

		configureMistralProvider(providers, vcfg, tokSrc)
		configureMaaSProviders(providers, vcfg, tokSrc)

		for _, name := range []string{"mistral", "deepseek-v3", "zai", "xai"} {
			p := findProvider(t, providers, name)
			if p.UpstreamURL != "https://aiplatform.us.rep.googleapis.com" {
				t.Errorf("%s UpstreamURL = %q, want us REP endpoint", name, p.UpstreamURL)
			}
			gotPath := p.PathRewriter.RewritePath("example-model", false)
			if !strings.Contains(gotPath, "/locations/us/") {
				t.Errorf("%s RewritePath = %q, want /locations/us/", name, gotPath)
			}
			if strings.Contains(gotPath, "/locations/global/") {
				t.Errorf("%s RewritePath must not target global: %q", name, gotPath)
			}
		}
	})

	t.Run("non_strict allows global MaaS defaults", func(t *testing.T) {
		providers := proxy.DefaultProviders()
		vcfg := VertexAIConfig{
			ProjectID:       "example-proj",
			Region:          "us",
			StrictResidency: false,
		}
		configureMaaSProviders(providers, vcfg, tokSrc)

		for _, name := range []string{"deepseek-v3", "zai", "xai"} {
			p := findProvider(t, providers, name)
			if p.UpstreamURL != "https://aiplatform.googleapis.com" {
				t.Errorf("%s UpstreamURL = %q, want global endpoint when strict_residency=false", name, p.UpstreamURL)
			}
		}
	})
}
