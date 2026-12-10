package factory

import (
	"fmt"
	"net/http"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/llm/anthropic"
	"github.com/yankeguo/weft/internal/llm/gemini"
	"github.com/yankeguo/weft/internal/llm/openai"
)

// NewProvider returns the native HTTP/SSE Provider implementation for the model's protocol.
func NewProvider(model *config.ModelConfig, client *http.Client) (llm.Provider, error) {
	if model == nil {
		return nil, fmt.Errorf("model config is nil")
	}
	switch model.Provider {
	case config.ProviderOpenAI:
		return openai.NewChatProvider(client), nil
	case config.ProviderOpenAIResponses:
		return openai.NewResponsesProvider(client), nil
	case config.ProviderAnthropic:
		return anthropic.NewProvider(client), nil
	case config.ProviderGemini:
		return gemini.NewProvider(client), nil
	default:
		return nil, fmt.Errorf("unsupported provider %q for model %q", model.Provider, model.Name)
	}
}
