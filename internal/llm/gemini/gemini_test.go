package gemini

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

func TestGeminiStreamAndThoughtSignature(t *testing.T) {
	var capturedBody map[string]any
	var capturedKey string
	var capturedURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedKey = r.Header.Get("x-goog-api-key")
		capturedURL = r.URL.RequestURI()
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)

		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"candidates":[{"content":{"parts":[{"thought":true,"text":"Analyzing...","thoughtSignature":"sig_think_1"}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"Checking file."}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read_file","args":{"path":"README.md"}},"thoughtSignature":"sig_fc_1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":80,"candidatesTokenCount":30,"thoughtsTokenCount":12}}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
	}))
	defer srv.Close()

	model := &config.ModelConfig{
		Name:      "gemini-test",
		Provider:  config.ProviderGemini,
		URL:       srv.URL,
		Model:     "gemini-2.5-pro",
		APIKey:    "gm-key",
		Vision:    true,
		Tools:     true,
		Streaming: true,
		Thinking:  config.ThinkingConfig{Enabled: true, Effort: config.EffortHigh, Explicit: true},
	}

	prevCall := llm.ToolCallPart("gemini_call_0", "read_file", json.RawMessage(`{"path":"pic.png"}`))
	prevCall.ThoughtSignature = "sig_prev_fc"

	req := &llm.GenerateRequest{
		Model:        model,
		SystemPrompt: "System prompt",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("Hi")}},
			{Role: llm.RoleAssistant, Parts: []llm.ContentPart{prevCall}},
			{Role: llm.RoleTool, Parts: []llm.ContentPart{
				llm.ToolResultPart("gemini_call_0", "read_file", []llm.ContentPart{
					llm.TextPart("ok"),
					llm.ImagePart("image/png", []byte{9, 8, 7}, "pic.png"),
				}, false),
			}},
		},
		Tools: []llm.ToolDefinition{
			{
				Name:        "read_file",
				Description: "Read file",
				Parameters:  json.RawMessage(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","additionalProperties":false,"properties":{"path":{"type":"string"}}}`),
			},
		},
	}

	p := NewProvider(srv.Client())
	resp, err := p.Stream(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if capturedKey != "gm-key" {
		t.Fatalf("unexpected api key header: %q", capturedKey)
	}
	if capturedURL != "/models/gemini-2.5-pro:streamGenerateContent?alt=sse" {
		t.Fatalf("unexpected URL: %q", capturedURL)
	}
	rawBody, _ := json.Marshal(capturedBody)
	if !strings.Contains(string(rawBody), `"thoughtSignature":"sig_prev_fc"`) {
		t.Fatalf("previous thoughtSignature not echoed: %s", string(rawBody))
	}
	if !strings.Contains(string(rawBody), `"thinkingLevel":"HIGH"`) {
		t.Fatalf("missing thinkingLevel HIGH: %s", string(rawBody))
	}
	if strings.Contains(string(rawBody), "additionalProperties") || strings.Contains(string(rawBody), "$schema") {
		t.Fatalf("schema not sanitized for Gemini: %s", string(rawBody))
	}
	if !strings.Contains(string(rawBody), `"inlineData"`) {
		t.Fatalf("tool result image not included as inlineData: %s", string(rawBody))
	}

	tcs := resp.Message.ToolCalls()
	if len(tcs) != 1 || tcs[0].ThoughtSignature != "sig_fc_1" || tcs[0].ToolName != "read_file" {
		t.Fatalf("unexpected tool calls: %+v", tcs)
	}
	if resp.Usage.InputTokens != 80 || resp.Usage.OutputTokens != 30 || resp.Usage.ThinkingTokens != 12 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestGeminiSchemaSanitizationAndCrossProviderSignatureIsolation(t *testing.T) {
	// 1. Complex MCP-style schema with $defs/$ref, nullable anyOf, and a user property named "title".
	rawSchema := json.RawMessage(`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"$defs": {
			"Filter": {
				"type": "object",
				"properties": {
					"title": {"type": "string", "minLength": 1}
				},
				"additionalProperties": false
			}
		},
		"type": "object",
		"properties": {
			"filter": {"$ref": "#/$defs/Filter"},
			"tag": {"anyOf": [{"type": "string"}, {"type": "null"}]},
			"mode": {"const": "fast"}
		}
	}`)
	sanitized := sanitizeGeminiSchema(rawSchema)
	b, _ := json.Marshal(sanitized)
	s := string(b)
	for _, forbidden := range []string{"$schema", "$defs", "$ref", "additionalProperties", "anyOf", `"const"`} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("sanitized Gemini schema still contains %s: %s", forbidden, s)
		}
	}
	if !strings.Contains(s, `"title":{"minLength":1,"type":"string"}`) {
		t.Fatalf("expected user property named 'title' to be preserved: %s", s)
	}
	if !strings.Contains(s, `"nullable":true`) || !strings.Contains(s, `"enum":["fast"]`) {
		t.Fatalf("expected nullable flattening and const->enum conversion: %s", s)
	}

	// 2. Truncated SSE stream without finishReason must return an error, and Anthropic signature must not be sent.
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]}}]}\n\n")
	}))
	defer srv.Close()

	model := &config.ModelConfig{
		Name:      "gemini-trunc",
		Provider:  config.ProviderGemini,
		URL:       srv.URL,
		Model:     "models/gemini-2.5-pro",
		APIKey:    "k",
		Streaming: true,
	}
	req := &llm.GenerateRequest{
		Model: model,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("hi")}},
			{Role: llm.RoleAssistant, Parts: []llm.ContentPart{
				llm.ThinkingPartForProvider("anthropic thought", "sig_ant_only", config.ProviderAnthropic),
				llm.TextPart("ok"),
			}},
			{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("next")}},
		},
	}
	_, err := NewProvider(srv.Client()).Stream(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "stream ended unexpectedly") {
		t.Fatalf("expected truncated stream error, got: %v", err)
	}
	bodyBytes, _ := json.Marshal(capturedBody)
	if strings.Contains(string(bodyBytes), "sig_ant_only") {
		t.Fatalf("Gemini request must not echo Anthropic-owned thinking signature: %s", string(bodyBytes))
	}
}
