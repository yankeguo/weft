package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
)

func TestProviderStreamThinkingAndSignatureRoundTrip(t *testing.T) {
	var capturedBody map[string]any
	var capturedKey, capturedVer string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		capturedKey = r.Header.Get("x-api-key")
		capturedVer = r.Header.Get("anthropic-version")
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)

		w.Header().Set("Content-Type", "text/event-stream")
		events := []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"usage":{"input_tokens":120,"cache_read_input_tokens":30}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Step 1"}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Done!"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file"}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"go.mod\"}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":2}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":55}}`},
			{"message_stop", `{"type":"message_stop"}`},
		}
		for _, e := range events {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.name, e.data)
		}
	}))
	defer srv.Close()

	temp := 0.5
	model := &config.ModelConfig{
		Name:        "claude-test",
		Provider:    config.ProviderAnthropic,
		URL:         srv.URL,
		Model:       "claude-sonnet-4-6",
		APIKey:      "sk-ant-test",
		Vision:      true,
		Tools:       true,
		Streaming:   true,
		MaxTokens:   4000,
		Temperature: &temp, // Should be omitted because thinking is enabled!
		Thinking:    config.ThinkingConfig{Enabled: true, BudgetTokens: 4000, Explicit: true},
	}

	req := &llm.GenerateRequest{
		Model:        model,
		SystemPrompt: "Be crisp",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("Start")}},
			{
				Role: llm.RoleAssistant,
				Parts: []llm.ContentPart{
					llm.ThinkingPart("Old thought", "sig_prev"),
					llm.ToolCallPart("toolu_0", "read_file", json.RawMessage(`{"path":"img.png"}`)),
				},
			},
			{
				Role: llm.RoleTool,
				Parts: []llm.ContentPart{
					llm.ToolResultPart("toolu_0", "read_file", []llm.ContentPart{
						llm.TextPart("Loaded image"),
						llm.ImagePart("image/png", []byte{1, 2, 3}, "img.png"),
					}, false),
				},
			},
		},
		Tools: []llm.ToolDefinition{
			{Name: "read_file", Description: "Read file", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
	}

	p := NewProvider(srv.Client())
	resp, err := p.Stream(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if capturedKey != "sk-ant-test" || capturedVer != defaultAnthropicVersion {
		t.Fatalf("unexpected headers: key=%q ver=%q", capturedKey, capturedVer)
	}
	if _, hasTemp := capturedBody["temperature"]; hasTemp {
		t.Fatalf("temperature should be omitted when Anthropic thinking is enabled")
	}
	// Verify max_tokens was bumped above budget_tokens (4000 -> 8096)
	if maxTok, _ := capturedBody["max_tokens"].(float64); maxTok <= 4000 {
		t.Fatalf("expected max_tokens > 4000, got %v", maxTok)
	}
	// Verify previous thinking signature and tool_result image were sent
	rawJSON, _ := json.Marshal(capturedBody["messages"])
	if !strings.Contains(string(rawJSON), `"signature":"sig_prev"`) || !strings.Contains(string(rawJSON), `"type":"image"`) {
		t.Fatalf("messages missing signature or tool_result image: %s", string(rawJSON))
	}

	// Verify parsed assistant message preserves signature + text + tool_use
	if len(resp.Message.Parts) != 3 {
		t.Fatalf("expected 3 parts, got %+v", resp.Message.Parts)
	}
	if resp.Message.Parts[0].Type != llm.PartThinking || resp.Message.Parts[0].Signature != "sig_abc" {
		t.Fatalf("unexpected thinking part: %+v", resp.Message.Parts[0])
	}
	if resp.Message.Parts[1].Text != "Done!" {
		t.Fatalf("unexpected text part: %+v", resp.Message.Parts[1])
	}
	if resp.Message.Parts[2].ToolName != "read_file" || string(resp.Message.Parts[2].ToolArguments) != `{"path":"go.mod"}` {
		t.Fatalf("unexpected tool part: %+v", resp.Message.Parts[2])
	}
	if resp.Usage.InputTokens != 120 || resp.Usage.OutputTokens != 55 || resp.Usage.CacheReadTokens != 30 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestProviderParsesThinkingTokensAndEmptyToolInput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		events := []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"usage":{"input_tokens":40,"output_tokens":0}}}`},
			// Empty thinking block (should be omitted from final parts).
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			// Tool call whose arguments arrive directly on content_block_start (no input_json_delta).
			{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_empty","name":"search_models_dev","input":{"provider":"deepseek"}}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			// DeepSeek-style message_delta with output_tokens_details.thinking_tokens and cache_read_input_tokens.
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"input_tokens":40,"cache_read_input_tokens":256,"output_tokens":32,"output_tokens_details":{"thinking_tokens":18}}}`},
			{"message_stop", `{"type":"message_stop"}`},
		}
		for _, e := range events {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.name, e.data)
		}
	}))
	defer srv.Close()

	model := &config.ModelConfig{
		Name:      "ds-anthropic",
		Provider:  config.ProviderAnthropic,
		URL:       srv.URL,
		Model:     "deepseek-reasoner",
		APIKey:    "sk-test",
		Tools:     true,
		Streaming: true,
	}
	req := &llm.GenerateRequest{
		Model:    model,
		Messages: []llm.Message{{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("hi")}}},
	}
	resp, err := NewProvider(srv.Client()).Stream(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if len(resp.Message.Parts) != 1 || resp.Message.Parts[0].Type != llm.PartToolCall {
		t.Fatalf("expected empty thinking block skipped and 1 tool_use part, got %+v", resp.Message.Parts)
	}
	if string(resp.Message.Parts[0].ToolArguments) != `{"provider":"deepseek"}` {
		t.Fatalf("expected start input fallback args, got %s", string(resp.Message.Parts[0].ToolArguments))
	}
	if resp.Usage.ThinkingTokens != 18 || resp.Usage.CacheReadTokens != 256 || resp.Usage.OutputTokens != 32 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestAnthropicSkipsForeignSignatureAndRejectsTruncatedSSE(t *testing.T) {
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"half\"}}\n\n")
	}))
	defer srv.Close()

	model := &config.ModelConfig{
		Name:      "claude-trunc",
		Provider:  config.ProviderAnthropic,
		URL:       srv.URL,
		Model:     "claude-sonnet-4-6",
		APIKey:    "sk-ant",
		Streaming: true,
	}
	req := &llm.GenerateRequest{
		Model: model,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("hi")}},
			{Role: llm.RoleAssistant, Parts: []llm.ContentPart{
				llm.ThinkingPartForProvider("gemini thought", "sig_gemini_only", config.ProviderGemini),
				llm.TextPart("answer"),
			}},
			{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("next")}},
		},
	}
	_, err := NewProvider(srv.Client()).Stream(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "stream ended unexpectedly") {
		t.Fatalf("expected truncated stream error, got: %v", err)
	}
	raw, _ := json.Marshal(capturedBody)
	if strings.Contains(string(raw), "sig_gemini_only") {
		t.Fatalf("Anthropic request must not echo Gemini-owned signature: %s", string(raw))
	}
}
