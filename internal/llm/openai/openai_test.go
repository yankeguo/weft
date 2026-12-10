package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
)

func TestChatProviderStreamAndToolCalls(t *testing.T) {
	var attempts atomic.Int32
	var capturedBody map[string]any
	var capturedAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		capturedAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		// Return 429 on first attempt to verify retry logic.
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limited"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"choices":[{"delta":{"reasoning_content":"Let me think... "}}]}`,
			`{"choices":[{"delta":{"content":"Hello "}}]}`,
			`{"choices":[{"delta":{"content":"world!"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.txt\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":40,"prompt_tokens_details":{"cached_tokens":20},"completion_tokens_details":{"reasoning_tokens":15}}}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	model := &config.ModelConfig{
		Name:      "test-openai",
		Provider:  config.ProviderOpenAI,
		URL:       srv.URL,
		Model:     "gpt-5",
		APIKey:    "sk-test",
		Vision:    true,
		Tools:     true,
		Streaming: true,
		MaxTokens: 1024,
		Thinking:  config.ThinkingConfig{Enabled: true, Effort: config.EffortHigh, Explicit: true},
		ExtraBody: map[string]any{"service_tier": "auto"},
	}

	req := &llm.GenerateRequest{
		Model:        model,
		SystemPrompt: "Be helpful",
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Parts: []llm.ContentPart{
					llm.TextPart("Inspect this"),
					llm.ImagePart("image/png", []byte{0x89, 0x50, 0x4E, 0x47}, "img.png"),
				},
			},
		},
		Tools: []llm.ToolDefinition{
			{Name: "read_file", Description: "Read file", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
	}

	var gotText, gotThinking strings.Builder
	provider := NewChatProvider(srv.Client())
	resp, err := provider.Stream(context.Background(), req, func(ev llm.StreamEvent) error {
		switch ev.Type {
		case llm.EventTextDelta:
			gotText.WriteString(ev.Text)
		case llm.EventThinkingDelta:
			gotThinking.WriteString(ev.Thinking)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts (1 retry), got %d", attempts.Load())
	}
	if capturedAuth != "Bearer sk-test" {
		t.Fatalf("unexpected auth header: %q", capturedAuth)
	}
	if capturedBody["reasoning_effort"] != "high" || capturedBody["service_tier"] != "auto" {
		t.Fatalf("unexpected request fields: %+v", capturedBody)
	}
	if gotText.String() != "Hello world!" || gotThinking.String() != "Let me think... " {
		t.Fatalf("text=%q thinking=%q", gotText.String(), gotThinking.String())
	}
	tcs := resp.Message.ToolCalls()
	if len(tcs) != 1 || tcs[0].ToolName != "read_file" || string(tcs[0].ToolArguments) != `{"path":"a.txt"}` {
		t.Fatalf("unexpected tool calls: %+v", tcs)
	}
	if resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 40 || resp.Usage.CacheReadTokens != 20 || resp.Usage.ThinkingTokens != 15 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestChatProviderPreservesInTurnReasoningContentOnly(t *testing.T) {
	model := &config.ModelConfig{
		Name:      "deepseek-reasoner",
		Provider:  config.ProviderOpenAI,
		URL:       "https://api.deepseek.com",
		Model:     "deepseek-reasoner",
		Tools:     true,
		Streaming: true,
	}
	req := &llm.GenerateRequest{
		Model: model,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("Turn 1")}},
			{Role: llm.RoleAssistant, Parts: []llm.ContentPart{
				llm.ThinkingPart("Old turn thinking", ""),
				llm.TextPart("Turn 1 answer"),
			}},
			{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("Turn 2")}},
			{Role: llm.RoleAssistant, Parts: []llm.ContentPart{
				llm.ThinkingPart("Current turn reasoning", ""),
				llm.ToolCallPart("call_1", "read_file", json.RawMessage(`{"path":"a.txt"}`)),
			}},
			{Role: llm.RoleTool, Parts: []llm.ContentPart{
				llm.ToolResultPart("call_1", "read_file", []llm.ContentPart{llm.TextPart("ok")}, false),
			}},
		},
	}

	payload, err := buildChatPayload(req)
	if err != nil {
		t.Fatalf("buildChatPayload: %v", err)
	}
	wireMsgs := payload["messages"].([]map[string]any)
	// wireMsgs[1] is Turn 1 assistant (before last user message): must NOT include reasoning_content.
	if _, hasOld := wireMsgs[1]["reasoning_content"]; hasOld {
		t.Fatalf("expected old turn assistant message to omit reasoning_content, got %+v", wireMsgs[1])
	}
	// wireMsgs[3] is Turn 2 assistant (after last user message): MUST preserve reasoning_content.
	if got, _ := wireMsgs[3]["reasoning_content"].(string); got != "Current turn reasoning" {
		t.Fatalf("expected in-turn assistant message reasoning_content=%q, got %+v", "Current turn reasoning", wireMsgs[3])
	}

	// Official OpenAI URL never injects reasoning_content.
	model.URL = "https://api.openai.com/v1"
	payloadOfficial, err := buildChatPayload(req)
	if err != nil {
		t.Fatalf("buildChatPayload official: %v", err)
	}
	wireOfficial := payloadOfficial["messages"].([]map[string]any)
	if _, has := wireOfficial[3]["reasoning_content"]; has {
		t.Fatalf("official OpenAI URL must not send reasoning_content, got %+v", wireOfficial[3])
	}
}

func TestResponsesProviderStream(t *testing.T) {
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			`{"type":"response.reasoning_summary_text.delta","delta":"Plan step 1."}`,
			`{"type":"response.output_text.delta","delta":"Result: "}`,
			`{"type":"response.output_text.delta","delta":"42"}`,
			`{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_99","name":"glob"}}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"pattern\":\"*.go\"}"}`,
			`{"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_99","name":"glob","arguments":"{\"pattern\":\"*.go\"}"}}`,
			`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":50,"output_tokens":20,"output_tokens_details":{"reasoning_tokens":7}}}}`,
		}
		for _, e := range events {
			fmt.Fprintf(w, "data: %s\n\n", e)
		}
	}))
	defer srv.Close()

	model := &config.ModelConfig{
		Name:      "test-resp",
		Provider:  config.ProviderOpenAIResponses,
		URL:       srv.URL,
		Model:     "gpt-5",
		APIKey:    "sk-resp",
		Vision:    false, // verify image downgrade works cleanly
		Tools:     true,
		Streaming: true,
		Thinking:  config.ThinkingConfig{Enabled: true, Effort: config.EffortMedium, Explicit: true},
	}

	req := &llm.GenerateRequest{
		Model:        model,
		SystemPrompt: "System instructions",
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Parts: []llm.ContentPart{
					llm.TextPart("What is this?"),
					llm.ImagePart("image/png", []byte{1, 2, 3}, "old.png"),
				},
			},
		},
	}

	provider := NewResponsesProvider(srv.Client())
	resp, err := provider.Stream(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if capturedBody["instructions"] != "System instructions" {
		t.Fatalf("missing instructions: %+v", capturedBody)
	}
	// Ensure non-vision model downgraded the image to text placeholder
	rawInput, _ := json.Marshal(capturedBody["input"])
	if strings.Contains(string(rawInput), "input_image") || !strings.Contains(string(rawInput), "Image omitted") {
		t.Fatalf("expected non-vision image downgrade, got input=%s", string(rawInput))
	}
	if resp.Message.TextContent() != "Result: 42" {
		t.Fatalf("text = %q", resp.Message.TextContent())
	}
	tcs := resp.Message.ToolCalls()
	if len(tcs) != 1 || tcs[0].ToolCallID != "call_99" || tcs[0].ToolName != "glob" {
		t.Fatalf("unexpected tool calls: %+v", tcs)
	}
	if resp.Usage.ThinkingTokens != 7 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
}

func TestChatTruncatedStreamAndOfficialReasoningSampling(t *testing.T) {
	temp := 0.7
	topP := 0.9
	official := &config.ModelConfig{
		Name:        "o3-official",
		Provider:    config.ProviderOpenAI,
		URL:         "https://api.openai.com/v1",
		Model:       "o3",
		Temperature: &temp,
		TopP:        &topP,
		Thinking:    config.ThinkingConfig{Enabled: true, Effort: config.EffortHigh, Explicit: true},
	}
	payload, err := buildChatPayload(&llm.GenerateRequest{
		Model:    official,
		Messages: []llm.Message{{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("hi")}}},
	})
	if err != nil {
		t.Fatalf("buildChatPayload: %v", err)
	}
	if _, ok := payload["temperature"]; ok {
		t.Fatalf("expected temperature omitted on official OpenAI reasoning model")
	}
	if _, ok := payload["top_p"]; ok {
		t.Fatalf("expected top_p omitted on official OpenAI reasoning model")
	}

	// Truncated SSE stream without [DONE] or finish_reason returns error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"cut off\"}}]}\n\n")
	}))
	defer srv.Close()

	_, err = NewChatProvider(srv.Client()).Stream(context.Background(), &llm.GenerateRequest{
		Model: &config.ModelConfig{
			Name:      "trunc",
			Provider:  config.ProviderOpenAI,
			URL:       srv.URL,
			Model:     "gpt-4o",
			Streaming: true,
		},
		Messages: []llm.Message{{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("hi")}}},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "stream ended unexpectedly") {
		t.Fatalf("expected truncated stream error, got: %v", err)
	}
}
