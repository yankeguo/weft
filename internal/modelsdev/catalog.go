package modelsdev

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/yankeguo/weft/internal/config"
)

// DefaultAPIURL is the public models.dev registry endpoint.
const DefaultAPIURL = "https://models.dev/api.json"

// Provider represents a single model provider entry in models.dev/api.json.
type Provider struct {
	ID     string           `json:"id"`
	Name   string           `json:"name"`
	NPM    string           `json:"npm"`
	API    string           `json:"api"`
	Env    []string         `json:"env"`
	Doc    string           `json:"doc"`
	Models map[string]Model `json:"models"`
}

// Model represents a single model specification under a provider in models.dev/api.json.
type Model struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Description      string            `json:"description"`
	Family           string            `json:"family"`
	Attachment       bool              `json:"attachment"`
	Reasoning        bool              `json:"reasoning"`
	ReasoningOptions []ReasoningOption `json:"reasoning_options"`
	ToolCall         bool              `json:"tool_call"`
	Temperature      bool              `json:"temperature"`
	Status           string            `json:"status"`
	ReleaseDate      string            `json:"release_date"`
	Modalities       Modalities        `json:"modalities"`
	Limit            Limits            `json:"limit"`
	Cost             Cost              `json:"cost"`
}

// ReasoningOption describes thinking/reasoning configuration options reported by models.dev.
type ReasoningOption struct {
	Type   string   `json:"type"`
	Values []string `json:"values"`
}

// Modalities lists supported input and output modalities.
type Modalities struct {
	Input  []string `json:"input"`
	Output []string `json:"output"`
}

// Limits describes context window and max output token limits.
type Limits struct {
	Context int `json:"context"`
	Output  int `json:"output"`
}

// Cost describes per-million-token pricing metadata.
type Cost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// WeftProtocol maps a models.dev provider to a native weft protocol.
func (p Provider) WeftProtocol() string {
	npm := strings.ToLower(strings.TrimSpace(p.NPM))
	id := strings.ToLower(strings.TrimSpace(p.ID))
	switch {
	case npm == "@ai-sdk/anthropic" || id == "anthropic":
		return config.ProviderAnthropic
	case npm == "@ai-sdk/google" || id == "google":
		return config.ProviderGemini
	case npm == "@ai-sdk/openai" || id == "openai":
		return config.ProviderOpenAI
	default:
		return config.ProviderOpenAI
	}
}

// EffectiveBaseURL returns the provider's API base URL (falling back to weft's protocol default).
func (p Provider) EffectiveBaseURL() string {
	if u := strings.TrimSpace(p.API); u != "" {
		return strings.TrimRight(u, "/")
	}
	return config.DefaultBaseURL(p.WeftProtocol())
}

// EnvVars returns the deduplicated, non-empty environment variable names declared
// by this provider in models.dev (with GEMINI_API_KEY prioritized when present).
func (p Provider) EnvVars() []string {
	var out []string
	seen := make(map[string]struct{}, len(p.Env))
	for _, raw := range p.Env {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if idx := slices.Index(out, "GEMINI_API_KEY"); idx > 0 {
		out = append([]string{"GEMINI_API_KEY"}, append(out[:idx], out[idx+1:]...)...)
	}
	return out
}

// PreferredEnvVar picks the cleanest environment variable name for this provider.
func (p Provider) PreferredEnvVar() string {
	if envs := p.EnvVars(); len(envs) > 0 {
		return envs[0]
	}
	var b strings.Builder
	for _, r := range strings.ToUpper(p.ID) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "API_KEY"
	}
	return b.String() + "_API_KEY"
}

// ResolveEnvVar selects the first declared environment variable that already has
// a non-empty value according to lookup, falling back to PreferredEnvVar() when none are set.
func (p Provider) ResolveEnvVar(lookup func(string) (string, bool)) (envVar string, found bool) {
	if lookup != nil {
		for _, k := range p.EnvVars() {
			if v, ok := lookup(k); ok && strings.TrimSpace(v) != "" {
				return k, true
			}
		}
	}
	return p.PreferredEnvVar(), false
}

// SupportsVision reports whether the model accepts image input.
func (m Model) SupportsVision() bool {
	for _, mod := range m.Modalities.Input {
		low := strings.ToLower(strings.TrimSpace(mod))
		if low == "image" || strings.HasPrefix(low, "image/") {
			return true
		}
	}
	return false
}

// EffortOptions extracts supported weft thinking effort levels from ReasoningOptions.
func (m Model) EffortOptions() []string {
	var out []string
	seen := make(map[string]bool)
	for _, opt := range m.ReasoningOptions {
		for _, v := range opt.Values {
			low := strings.ToLower(strings.TrimSpace(v))
			if low != "" && config.IsValidEffort(low) && !seen[low] {
				seen[low] = true
				out = append(out, low)
			}
		}
	}
	return out
}

// DefaultThinkingEffort returns a sensible default effort when reasoning is supported.
func (m Model) DefaultThinkingEffort() string {
	if !m.Reasoning {
		return ""
	}
	opts := m.EffortOptions()
	if slices.Contains(opts, config.EffortMedium) {
		return config.EffortMedium
	}
	for _, opt := range opts {
		if opt != config.EffortNone {
			return opt
		}
	}
	return config.EffortMedium
}

// SuggestedLocalName produces a clean local filename stem for ./models/<name>.md.
func (m Model) SuggestedLocalName() string {
	id := strings.TrimSpace(m.ID)
	if idx := strings.LastIndex(id, "/"); idx >= 0 && idx+1 < len(id) {
		id = id[idx+1:]
	}
	id = strings.TrimLeft(id, "~.:")
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-.")
	if res == "" {
		return "default-model"
	}
	return res
}

// Catalog holds the parsed models.dev registry.
type Catalog struct {
	Providers    map[string]Provider
	FromFallback bool   // True when loaded from the build-time embedded snapshot
	FetchError   string // Non-empty when FromFallback is true, describing why live fetch failed
}

// Parse decodes and normalizes a models.dev JSON stream into a Catalog.
func Parse(r io.Reader) (*Catalog, error) {
	var raw map[string]Provider
	if err := json.NewDecoder(r).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode models.dev catalog: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("models.dev catalog is empty")
	}

	// Normalize missing IDs from map keys.
	cleaned := make(map[string]Provider, len(raw))
	for pid, p := range raw {
		if p.ID == "" {
			p.ID = pid
		}
		if p.Name == "" {
			p.Name = p.ID
		}
		models := make(map[string]Model, len(p.Models))
		for mid, m := range p.Models {
			if m.ID == "" {
				m.ID = mid
			}
			if m.Name == "" {
				m.Name = m.ID
			}
			models[mid] = m
		}
		p.Models = models
		cleaned[pid] = p
	}
	return &Catalog{Providers: cleaned}, nil
}

// Fetch downloads and parses models.dev/api.json.
// When the live fetch fails (excluding explicit caller context cancellation) and a
// build-time embedded snapshot is available, Fetch automatically returns the embedded
// catalog with FromFallback=true and FetchError populated.
func Fetch(ctx context.Context, client *http.Client, apiURL string) (*Catalog, error) {
	cat, fetchErr := fetchRemote(ctx, client, apiURL)
	if fetchErr == nil {
		return cat, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, fetchErr
	}
	fallback, embErr := LoadEmbedded()
	if embErr != nil {
		return nil, fetchErr
	}
	fallback.FromFallback = true
	fallback.FetchError = fetchErr.Error()
	return fallback, nil
}

func fetchRemote(ctx context.Context, client *http.Client, apiURL string) (*Catalog, error) {
	if strings.TrimSpace(apiURL) == "" {
		apiURL = DefaultAPIURL
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build models.dev request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "weft-setup")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", apiURL, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetch %s: HTTP %d", apiURL, resp.StatusCode)
	}

	return Parse(io.LimitReader(resp.Body, 64*1024*1024))
}

var popularProviderOrder = map[string]int{
	"anthropic":    1,
	"openai":       2,
	"google":       3,
	"deepseek":     4,
	"openrouter":   5,
	"xai":          6,
	"groq":         7,
	"mistral":      8,
	"moonshotai":   9,
	"zhipuai":      10,
	"zai":          11,
	"alibaba":      12,
	"siliconflow":  13,
	"togetherai":   14,
	"fireworks-ai": 15,
	"ollama-cloud": 16,
}

func providerRank(id string) int {
	if r, ok := popularProviderOrder[strings.ToLower(id)]; ok {
		return r
	}
	return 1000
}

// FilterProviders returns providers matching query (empty = all) with popular providers first.
func (c *Catalog) FilterProviders(query string) []Provider {
	if c == nil {
		return nil
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var out []Provider
	for _, p := range c.Providers {
		if len(p.Models) == 0 {
			continue
		}
		if q == "" ||
			strings.Contains(strings.ToLower(p.ID), q) ||
			strings.Contains(strings.ToLower(p.Name), q) ||
			slices.ContainsFunc(p.Env, func(e string) bool {
				return strings.Contains(strings.ToLower(e), q)
			}) {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b Provider) int {
		ra, rb := providerRank(a.ID), providerRank(b.ID)
		if ra != rb {
			return ra - rb
		}
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.ID), strings.ToLower(b.ID))
	})
	return out
}

// FilterModels returns a provider's models matching query, sorted with active & newer models first.
func (c *Catalog) FilterModels(providerID, query string) []Model {
	if c == nil {
		return nil
	}
	p, ok := c.Providers[providerID]
	if !ok {
		return nil
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var out []Model
	for _, m := range p.Models {
		if q == "" ||
			strings.Contains(strings.ToLower(m.ID), q) ||
			strings.Contains(strings.ToLower(m.Name), q) ||
			strings.Contains(strings.ToLower(m.Family), q) {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b Model) int {
		aDep := strings.EqualFold(a.Status, "deprecated")
		bDep := strings.EqualFold(b.Status, "deprecated")
		if aDep != bDep {
			if aDep {
				return 1
			}
			return -1
		}
		if a.ReleaseDate != b.ReleaseDate {
			return strings.Compare(b.ReleaseDate, a.ReleaseDate)
		}
		return strings.Compare(strings.ToLower(a.ID), strings.ToLower(b.ID))
	})
	return out
}

// SearchHit pairs a matched provider and model from SearchModels.
type SearchHit struct {
	Provider Provider
	Model    Model
}

// SearchModels searches across all providers and models in the catalog.
func (c *Catalog) SearchModels(providerQuery, modelQuery string, limit int) []SearchHit {
	if c == nil {
		return nil
	}
	if limit <= 0 {
		limit = 20
	}
	providers := c.FilterProviders(providerQuery)
	var hits []SearchHit
	for _, p := range providers {
		models := c.FilterModels(p.ID, modelQuery)
		for _, m := range models {
			hits = append(hits, SearchHit{Provider: p, Model: m})
			if len(hits) >= limit {
				return hits
			}
		}
	}
	return hits
}
