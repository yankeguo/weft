package modelsdev

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
	if cat.FromFallback {
		t.Fatalf("expected live fetch to have FromFallback=false")
	}
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestFetchFallsBackToEmbeddedSnapshot(t *testing.T) {
	snapshotJSON := []byte(`{
		"openai": {
			"id": "openai",
			"name": "OpenAI",
			"npm": "@ai-sdk/openai",
			"env": ["OPENAI_API_KEY"],
			"models": {
				"gpt-5": {
					"id": "gpt-5",
					"name": "GPT-5",
					"reasoning": true,
					"tool_call": true,
					"modalities": {"input": ["text", "image"], "output": ["text"]},
					"limit": {"context": 400000, "output": 128000}
				}
			}
		}
	}`)

	failingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	}))
	defer failingSrv.Close()

	origHook := readEmbeddedSnapshot
	t.Cleanup(func() { readEmbeddedSnapshot = origHook })

	t.Run("gzip snapshot used on HTTP failure", func(t *testing.T) {
		gzData := gzipBytes(t, snapshotJSON)
		readEmbeddedSnapshot = func() ([]byte, bool, error) {
			return gzData, true, nil
		}
		if !HasEmbedded() {
			t.Fatalf("expected HasEmbedded() == true")
		}

		cat, err := Fetch(context.Background(), failingSrv.Client(), failingSrv.URL)
		if err != nil {
			t.Fatalf("expected fallback catalog without error, got %v", err)
		}
		if !cat.FromFallback {
			t.Fatalf("expected FromFallback=true")
		}
		if !strings.Contains(cat.FetchError, "HTTP 503") {
			t.Fatalf("expected FetchError to record HTTP 503, got %q", cat.FetchError)
		}
		if _, ok := cat.Providers["openai"].Models["gpt-5"]; !ok {
			t.Fatalf("expected embedded openai/gpt-5 model, got %+v", cat.Providers)
		}
	})

	t.Run("raw json snapshot used on HTTP failure", func(t *testing.T) {
		readEmbeddedSnapshot = func() ([]byte, bool, error) {
			return snapshotJSON, false, nil
		}

		cat, err := Fetch(context.Background(), failingSrv.Client(), failingSrv.URL)
		if err != nil {
			t.Fatalf("expected fallback catalog without error, got %v", err)
		}
		if !cat.FromFallback || len(cat.Providers) != 1 {
			t.Fatalf("unexpected fallback catalog: %+v", cat)
		}
	})

	t.Run("returns live fetch error when no snapshot embedded", func(t *testing.T) {
		readEmbeddedSnapshot = func() ([]byte, bool, error) {
			return nil, false, ErrNoEmbeddedCatalog
		}
		if HasEmbedded() {
			t.Fatalf("expected HasEmbedded() == false")
		}

		cat, err := Fetch(context.Background(), failingSrv.Client(), failingSrv.URL)
		if err == nil || cat != nil {
			t.Fatalf("expected error without embedded snapshot, got cat=%v err=%v", cat, err)
		}
		if !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("expected HTTP 503 error, got %v", err)
		}
	})

	t.Run("does not mask explicit context cancellation", func(t *testing.T) {
		gzData := gzipBytes(t, snapshotJSON)
		readEmbeddedSnapshot = func() ([]byte, bool, error) {
			return gzData, true, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		cat, err := Fetch(ctx, failingSrv.Client(), failingSrv.URL)
		if err == nil || cat != nil {
			t.Fatalf("expected canceled fetch to return error, got cat=%v err=%v", cat, err)
		}
	})
}

func TestRealEmbeddedFS(t *testing.T) {
	if !HasEmbedded() {
		if _, err := LoadEmbedded(); err != ErrNoEmbeddedCatalog {
			t.Fatalf("expected ErrNoEmbeddedCatalog when no snapshot is generated, got %v", err)
		}
		return
	}
	cat, err := LoadEmbedded()
	if err != nil {
		t.Fatalf("LoadEmbedded failed on generated snapshot: %v", err)
	}
	if !cat.FromFallback {
		t.Fatalf("expected FromFallback=true on LoadEmbedded()")
	}
	provs := cat.FilterProviders("")
	if len(provs) == 0 {
		t.Fatalf("expected non-empty providers in real embedded snapshot")
	}
	t.Logf("verified real embedded models.dev snapshot: %d providers", len(provs))
}

func TestProviderEnvResolution(t *testing.T) {
	google := Provider{
		ID:  "google",
		Env: []string{"GOOGLE_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"},
	}
	if got := google.EnvVars(); !slices.Equal(got, []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}) {
		t.Fatalf("google.EnvVars() = %v", got)
	}
	if ev, ok := google.ResolveEnvVar(func(k string) (string, bool) {
		if k == "GOOGLE_API_KEY" {
			return "AIza-test", true
		}
		return "", false
	}); !ok || ev != "GOOGLE_API_KEY" {
		t.Fatalf("expected GOOGLE_API_KEY resolved, got ev=%q ok=%v", ev, ok)
	}
	if ev, ok := google.ResolveEnvVar(func(k string) (string, bool) {
		return "set", true
	}); !ok || ev != "GEMINI_API_KEY" {
		t.Fatalf("expected GEMINI_API_KEY preferred when both set, got ev=%q ok=%v", ev, ok)
	}
	if ev, ok := google.ResolveEnvVar(func(string) (string, bool) { return "", false }); ok || ev != "GEMINI_API_KEY" {
		t.Fatalf("expected fallback GEMINI_API_KEY with ok=false, got ev=%q ok=%v", ev, ok)
	}

	customNamed := Provider{
		ID:  "custom-auth",
		Env: []string{"MY_PROVIDER_AUTH"},
	}
	if ev, ok := customNamed.ResolveEnvVar(func(k string) (string, bool) {
		if k == "MY_PROVIDER_AUTH" {
			return "tok-123", true
		}
		return "", false
	}); !ok || ev != "MY_PROVIDER_AUTH" {
		t.Fatalf("expected declared env var used directly without suffix guessing, got ev=%q ok=%v", ev, ok)
	}

	cat := &Catalog{
		Providers: map[string]Provider{
			"alibaba": {
				ID:     "alibaba",
				Name:   "Alibaba",
				Env:    []string{"DASHSCOPE_API_KEY"},
				Models: map[string]Model{"qwen-max": {ID: "qwen-max", Name: "Qwen Max"}},
			},
		},
	}
	matched := cat.FilterProviders("dashscope")
	if len(matched) != 1 || matched[0].ID != "alibaba" {
		t.Fatalf("expected FilterProviders to match env var name, got %+v", matched)
	}
}
