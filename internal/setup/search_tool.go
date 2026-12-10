package setup

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/yankeguo/weft/internal/modelsdev"
	"github.com/yankeguo/weft/internal/tools"
)

// SearchModelsDevTool is a setup-only tool allowing the setup AI to query accurate model
// metadata (model ID, API URL, protocol, env var, context window, vision, reasoning) from models.dev.
type SearchModelsDevTool struct {
	Client *http.Client
	APIURL string

	mu      sync.Mutex
	catalog *modelsdev.Catalog
}

// NewSearchModelsDevTool creates a tool optionally seeded with an already-fetched catalog.
func NewSearchModelsDevTool(client *http.Client, apiURL string, cached *modelsdev.Catalog) *SearchModelsDevTool {
	return &SearchModelsDevTool{
		Client:  client,
		APIURL:  apiURL,
		catalog: cached,
	}
}

func (t *SearchModelsDevTool) Name() string { return "search_models_dev" }
func (t *SearchModelsDevTool) Description() string {
	return "Search the models.dev catalog for provider API URLs, model IDs, context/output token limits, vision support, reasoning efforts, and environment variable names."
}
func (t *SearchModelsDevTool) Mutating() bool { return false }
func (t *SearchModelsDevTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "provider": { "type": "string", "description": "Optional provider ID or name substring (e.g. 'anthropic', 'openai', 'google', 'deepseek', 'openrouter')." },
    "query": { "type": "string", "description": "Optional model ID or name substring (e.g. 'sonnet', 'gpt-5', 'gemini-2.5', 'deepseek')." },
    "limit": { "type": "integer", "description": "Maximum number of results to return (default 15, max 40)." }
  }
}`)
}

func (t *SearchModelsDevTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Provider string `json:"provider"`
		Query    string `json:"query"`
	}
	_ = json.Unmarshal(args, &in)
	var filters []string
	if in.Provider != "" {
		filters = append(filters, "provider="+in.Provider)
	}
	if in.Query != "" {
		filters = append(filters, fmt.Sprintf("query=%q", in.Query))
	}
	if len(filters) == 0 {
		return "search_models_dev", ""
	}
	return "search_models_dev " + strings.Join(filters, " "), ""
}

func (t *SearchModelsDevTool) getCatalog(ctx context.Context) (*modelsdev.Catalog, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.catalog != nil {
		return t.catalog, nil
	}
	cat, err := modelsdev.Fetch(ctx, t.Client, t.APIURL)
	if err != nil {
		return nil, err
	}
	t.catalog = cat
	return cat, nil
}

func (t *SearchModelsDevTool) Execute(ctx context.Context, _ *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Provider string `json:"provider"`
		Query    string `json:"query"`
		Limit    int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 15
	}
	if limit > 40 {
		limit = 40
	}

	cat, err := t.getCatalog(ctx)
	if err != nil {
		return tools.ErrorResult(fmt.Sprintf("failed to fetch models.dev catalog: %v", err)), nil
	}

	hits := cat.SearchModels(in.Provider, in.Query, limit)
	if len(hits) == 0 {
		if cat.FromFallback {
			return tools.TextResult("No matching models found in built-in models.dev snapshot."), nil
		}
		return tools.TextResult("No matching models found in models.dev."), nil
	}

	var sb strings.Builder
	if cat.FromFallback {
		fmt.Fprintf(&sb, "Found %d match(es) in built-in models.dev snapshot (live fetch failed):\n\n", len(hits))
	} else {
		fmt.Fprintf(&sb, "Found %d match(es) in models.dev:\n\n", len(hits))
	}
	for _, h := range hits {
		p := h.Provider
		m := h.Model
		fmt.Fprintf(&sb, "- provider_id=%s (%s) | weft_protocol=%s | url=%s | env=%s\n",
			p.ID, p.Name, p.WeftProtocol(), p.EffectiveBaseURL(), p.PreferredEnvVar())
		fmt.Fprintf(&sb, "  model_id=%s | name=%s | vision=%v | tools=%v | reasoning=%v | context=%d | max_output=%d\n",
			m.ID, m.Name, m.SupportsVision(), m.ToolCall, m.Reasoning, m.Limit.Context, m.Limit.Output)
		if opts := m.EffortOptions(); len(opts) > 0 {
			fmt.Fprintf(&sb, "  reasoning_efforts=%s\n", strings.Join(opts, ", "))
		}
		if m.Description != "" {
			fmt.Fprintf(&sb, "  description=%s\n", m.Description)
		}
	}
	return tools.TextResult(sb.String()), nil
}
