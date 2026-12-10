package modelsdev

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yankeguo/weft/internal/config"
)

func TestFetchAndMapCatalog(t *testing.T) {
	mockJSON := `{
		"anthropic": {
			"id": "anthropic",
			"name": "Anthropic",
			"npm": "@ai-sdk/anthropic",
			"env": ["ANTHROPIC_API_KEY"],
			"models": {
				"claude-sonnet-4-6": {
					"id": "claude-sonnet-4-6",
					"name": "Claude Sonnet 4.6",
					"reasoning": true,
					"reasoning_options": [{"type": "effort", "values": ["low", "medium", "high", "max"]}],
					"tool_call": true,
					"release_date": "2026-02-01",
					"modalities": {"input": ["text", "image"], "output": ["text"]},
					"limit": {"context": 200000, "output": 16384}
				}
			}
		},
		"google": {
			"id": "google",
			"name": "Google",
			"npm": "@ai-sdk/google",
			"env": ["GOOGLE_API_KEY", "GEMINI_API_KEY"],
			"models": {
				"gemini-2.5-pro": {
					"id": "gemini-2.5-pro",
					"name": "Gemini 2.5 Pro",
					"reasoning": true,
					"tool_call": true,
					"modalities": {"input": ["text", "image"], "output": ["text"]},
					"limit": {"context": 1000000, "output": 8192}
				}
			}
		},
		"deepseek": {
			"id": "deepseek",
			"name": "DeepSeek",
			"npm": "@ai-sdk/openai-compatible",
			"api": "https://api.deepseek.com",
			"env": ["DEEPSEEK_API_KEY"],
			"models": {
				"deepseek-chat": {
					"id": "deepseek-chat",
					"name": "DeepSeek Chat",
					"reasoning": false,
					"tool_call": true,
					"modalities": {"input": ["text"], "output": ["text"]},
					"limit": {"context": 128000, "output": 8192}
				},
				"old-model": {
					"id": "old-model",
					"name": "Old Model",
					"status": "deprecated",
					"release_date": "2026-12-01"
				}
			}
		}
	}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(mockJSON))
	}))
	defer srv.Close()

	cat, err := Fetch(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("Fetch failed: %v", err)
	}

	provs := cat.FilterProviders("")
	if len(provs) != 3 || provs[0].ID != "anthropic" || provs[1].ID != "google" || provs[2].ID != "deepseek" {
		t.Fatalf("unexpected provider order: %+v", provs)
	}

	// Verify protocol, base URL, and env var mapping
	if cat.Providers["anthropic"].WeftProtocol() != config.ProviderAnthropic {
		t.Fatalf("anthropic protocol mismatch")
	}
	if cat.Providers["google"].WeftProtocol() != config.ProviderGemini || cat.Providers["google"].PreferredEnvVar() != "GEMINI_API_KEY" {
		t.Fatalf("google mapping mismatch: %+v", cat.Providers["google"])
	}
	ds := cat.Providers["deepseek"]
	if ds.WeftProtocol() != config.ProviderOpenAI || ds.EffectiveBaseURL() != "https://api.deepseek.com" {
		t.Fatalf("deepseek mapping mismatch: %+v", ds)
	}

	// Verify deprecated models sort last
	dsModels := cat.FilterModels("deepseek", "")
	if len(dsModels) != 2 || dsModels[0].ID != "deepseek-chat" || dsModels[1].ID != "old-model" {
		t.Fatalf("unexpected deepseek model order: %+v", dsModels)
	}

	// Verify vision & thinking mapping
	claude := cat.Providers["anthropic"].Models["claude-sonnet-4-6"]
	if !claude.SupportsVision() || claude.DefaultThinkingEffort() != config.EffortMedium {
		t.Fatalf("unexpected claude caps: vision=%v effort=%q", claude.SupportsVision(), claude.DefaultThinkingEffort())
	}
	if ds.Models["deepseek-chat"].SupportsVision() || ds.Models["deepseek-chat"].DefaultThinkingEffort() != "" {
		t.Fatalf("unexpected deepseek-chat caps")
	}

	// Verify cross-provider search
	hits := cat.SearchModels("anth", "sonnet", 5)
	if len(hits) != 1 || hits[0].Model.ID != "claude-sonnet-4-6" {
		t.Fatalf("unexpected search hits: %+v", hits)
	}
}
