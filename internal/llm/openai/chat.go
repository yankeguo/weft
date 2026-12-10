package openai

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
)

// ChatProvider implements the OpenAI Chat Completions protocol (/chat/completions).
type ChatProvider struct {
	Client *http.Client
}

// NewChatProvider creates an OpenAI Chat Completions provider.
func NewChatProvider(client *http.Client) *ChatProvider {
	if client == nil {
		client = llm.NewHTTPClient()
	}
	return &ChatProvider{Client: client}
}

func (p *ChatProvider) Stream(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	if emit == nil {
		emit = func(llm.StreamEvent) error { return nil }
	}
	ctx, cancel := context.WithTimeout(ctx, req.Model.EffectiveTimeout())
	defer cancel()

	payload, err := buildChatPayload(req)
	if err != nil {
		return nil, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("openai marshal request: %w", err)
	}

	headers := buildOpenAIHeaders(req.Model)
	endpoint := req.Model.EffectiveURL() + "/chat/completions"

	httpResp, err := llm.DoJSONRequest(ctx, p.Client, config.ProviderOpenAI, http.MethodPost, endpoint, headers, bodyBytes)
	if err != nil {
		return nil, err
	}
	defer llm.DrainAndClose(httpResp.Body)

	thinking := req.EffectiveThinking()
	if !req.Model.Streaming {
		return parseChatNonStream(httpResp.Body, thinking.ShouldIncludeThoughts(), emit)
	}
	return parseChatStream(ctx, httpResp.Body, thinking.ShouldIncludeThoughts(), emit)
}

func buildOpenAIHeaders(m *config.ModelConfig) map[string]string {
	defaults := make(map[string]string, 1)
	if m.APIKey != "" {
		defaults["Authorization"] = "Bearer " + m.APIKey
	}
	return llm.BuildHeaders(defaults, m.Headers)
}

func randomCallID(prefix string, idx int) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, idx)
	}
	return fmt.Sprintf("%s_%s_%d", prefix, hex.EncodeToString(b[:]), idx)
}

func formatOpenAIToolContent(texts []string, isError bool) string {
	out := strings.Join(texts, "\n")
	if isError && out != "" {
		lower := strings.ToLower(strings.TrimSpace(out))
		if !strings.HasPrefix(lower, "error:") && !strings.HasPrefix(lower, "[error") {
			out = "Error: " + out
		}
	}
	return out
}

func buildChatPayload(req *llm.GenerateRequest) (map[string]any, error) {
	m := req.Model
	msgs := llm.PrepareMessages(req.Messages, m.Vision)
	wireMsgs := make([]map[string]any, 0, len(msgs)+1)

	if strings.TrimSpace(req.SystemPrompt) != "" {
		wireMsgs = append(wireMsgs, map[string]any{
			"role":    "system",
			"content": req.SystemPrompt,
		})
	}

	// Locate the last user message so reasoning_content is preserved for in-turn
	// assistant tool-call loops (required by DeepSeek Reasoner and similar providers)
	// while omitted on older user turns to save tokens and avoid cross-provider issues.
	lastUserIdx := -1
	for i, msg := range msgs {
		if msg.Role == llm.RoleUser {
			lastUserIdx = i
		}
	}
	includeReasoningContent := !isOfficialOpenAIURL(m.EffectiveURL())

	for i, msg := range msgs {
		switch msg.Role {
		case llm.RoleSystem:
			if txt := msg.TextContent(); txt != "" {
				wireMsgs = append(wireMsgs, map[string]any{"role": "system", "content": txt})
			}
		case llm.RoleUser:
			if !msg.HasImages() {
				wireMsgs = append(wireMsgs, map[string]any{
					"role":    "user",
					"content": msg.TextContent(),
				})
			} else {
				content := make([]map[string]any, 0, len(msg.Parts))
				for _, part := range msg.Parts {
					switch part.Type {
					case llm.PartText:
						if part.Text != "" {
							content = append(content, map[string]any{"type": "text", "text": part.Text})
						}
					case llm.PartImage:
						content = append(content, chatImageBlock(part))
					}
				}
				wireMsgs = append(wireMsgs, map[string]any{
					"role":    "user",
					"content": content,
				})
			}
		case llm.RoleAssistant:
			am := map[string]any{"role": "assistant"}
			txt := msg.TextContent()
			tcs := msg.ToolCalls()
			if txt != "" || len(tcs) == 0 {
				am["content"] = txt
			}
			if includeReasoningContent && i > lastUserIdx {
				if thinking := msg.ThinkingContent(); thinking != "" {
					am["reasoning_content"] = thinking
				}
			}
			if len(tcs) > 0 {
				wireCalls := make([]map[string]any, 0, len(tcs))
				for _, tc := range tcs {
					wireCalls = append(wireCalls, map[string]any{
						"id":   tc.ToolCallID,
						"type": "function",
						"function": map[string]any{
							"name":      tc.ToolName,
							"arguments": string(llm.SafeJSONArgs(tc.ToolArguments)),
						},
					})
				}
				am["tool_calls"] = wireCalls
			}
			wireMsgs = append(wireMsgs, am)
		case llm.RoleTool:
			// OpenAI Chat Completions tool messages only accept text content widely;
			// forward any returned images via an immediately following user message.
			var extraImages []map[string]any
			for _, part := range msg.Parts {
				if part.Type != llm.PartToolResult {
					continue
				}
				var textParts []string
				for _, rp := range part.ToolResult {
					switch rp.Type {
					case llm.PartText:
						textParts = append(textParts, rp.Text)
					case llm.PartImage:
						extraImages = append(extraImages,
							map[string]any{"type": "text", "text": fmt.Sprintf("[Image returned by tool %s: %s]", part.ToolName, rp.OrigName)},
							chatImageBlock(rp),
						)
						textParts = append(textParts, fmt.Sprintf("[Image %s attached in following user message]", rp.OrigName))
					}
				}
				wireMsgs = append(wireMsgs, map[string]any{
					"role":         "tool",
					"tool_call_id": part.ToolCallID,
					"content":      formatOpenAIToolContent(textParts, part.IsError),
				})
			}
			if len(extraImages) > 0 {
				wireMsgs = append(wireMsgs, map[string]any{
					"role":    "user",
					"content": extraImages,
				})
			}
		}
	}

	payload := map[string]any{
		"model":    m.EffectiveModelID(),
		"messages": wireMsgs,
		"stream":   m.Streaming,
	}
	if m.Streaming {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}

	if m.MaxTokens > 0 {
		if isOfficialOpenAIURL(m.EffectiveURL()) {
			payload["max_completion_tokens"] = m.MaxTokens
		} else {
			payload["max_tokens"] = m.MaxTokens
		}
	}

	thinking := req.EffectiveThinking()
	reasoningActive := thinking.Enabled && thinking.Effort != "" && thinking.Effort != config.EffortNone
	if reasoningActive {
		payload["reasoning_effort"] = thinking.Effort
	}

	// Official OpenAI reasoning models reject temperature / top_p when reasoning_effort is active.
	if !(isOfficialOpenAIURL(m.EffectiveURL()) && reasoningActive) {
		if temp := req.EffectiveTemperature(); temp != nil {
			payload["temperature"] = *temp
		}
		if m.TopP != nil {
			payload["top_p"] = *m.TopP
		}
	}
	if len(m.Stop) > 0 {
		payload["stop"] = m.Stop
	}

	if m.Tools && len(req.Tools) > 0 {
		wireTools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			wireTools = append(wireTools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  json.RawMessage(llm.SafeJSONArgs(t.Parameters)),
				},
			})
		}
		payload["tools"] = wireTools
	}

	if len(m.ExtraBody) > 0 {
		payload = llm.MergeExtraBody(payload, m.ExtraBody)
	}
	return payload, nil
}

func chatImageBlock(p llm.ContentPart) map[string]any {
	mime := p.MIMEType
	if mime == "" {
		mime = "image/png"
	}
	dataURI := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(p.Data)
	return map[string]any{
		"type": "image_url",
		"image_url": map[string]any{
			"url": dataURI,
		},
	}
}

func isOfficialOpenAIURL(u string) bool {
	return strings.Contains(strings.ToLower(u), "api.openai.com")
}

type chatStreamChunk struct {
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

type chatUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type toolCallAcc struct {
	id      string
	name    string
	args    strings.Builder
	started bool
}

func parseChatStream(ctx context.Context, r io.Reader, includeThoughts bool, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	var (
		textBuf     strings.Builder
		thinkingBuf strings.Builder
		toolAccs    = make(map[int]*toolCallAcc)
		nextSlot    int
		usage       llm.Usage
		stopReason  string
		sawDone     bool
	)

	err := llm.ReadSSE(ctx, r, func(ev llm.SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			sawDone = true
			return nil
		}
		var chunk chatStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("openai decode chunk: %w", err)
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return fmt.Errorf("openai stream error: %s", chunk.Error.Message)
		}
		if chunk.Usage != nil {
			if chunk.Usage.PromptTokens > 0 {
				usage.InputTokens = chunk.Usage.PromptTokens
			}
			if chunk.Usage.CompletionTokens > 0 {
				usage.OutputTokens = chunk.Usage.CompletionTokens
			}
			if chunk.Usage.PromptTokensDetails.CachedTokens > 0 {
				usage.CacheReadTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			if chunk.Usage.CompletionTokensDetails.ReasoningTokens > 0 {
				usage.ThinkingTokens = chunk.Usage.CompletionTokensDetails.ReasoningTokens
			}
			u := usage
			if err := emit(llm.StreamEvent{Type: llm.EventUsage, Usage: &u}); err != nil {
				return err
			}
		}
		for i, choice := range chunk.Choices {
			if len(chunk.Choices) > 1 && choice.Index != 0 {
				continue
			}
			if len(chunk.Choices) > 1 && i > 0 && choice.Index == 0 {
				continue
			}
			if choice.FinishReason != "" {
				stopReason = choice.FinishReason
			}
			reasoning := choice.Delta.ReasoningContent
			if reasoning == "" {
				reasoning = choice.Delta.Reasoning
			}
			if reasoning != "" {
				thinkingBuf.WriteString(reasoning)
				if includeThoughts {
					if err := emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: reasoning}); err != nil {
						return err
					}
				}
			}
			if choice.Delta.Content != "" {
				textBuf.WriteString(choice.Delta.Content)
				if err := emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: choice.Delta.Content}); err != nil {
					return err
				}
			}
			for _, tc := range choice.Delta.ToolCalls {
				slot := tc.Index
				acc, ok := toolAccs[slot]
				if ok && tc.ID != "" && acc.id != "" && tc.ID != acc.id {
					// Some gateways omit tool_calls[].index, causing multiple calls to share index 0.
					for {
						if _, exists := toolAccs[nextSlot]; !exists {
							slot = nextSlot
							nextSlot++
							break
						}
						nextSlot++
					}
					ok = false
				}
				if !ok {
					acc = &toolCallAcc{}
					toolAccs[slot] = acc
					if slot >= nextSlot {
						nextSlot = slot + 1
					}
				}
				if tc.ID != "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" {
					acc.name = tc.Function.Name
				}
				if !acc.started && acc.name != "" {
					if acc.id == "" {
						acc.id = randomCallID("call", slot)
					}
					acc.started = true
					if err := emit(llm.StreamEvent{
						Type:       llm.EventToolCallStart,
						ToolCallID: acc.id,
						ToolName:   acc.name,
					}); err != nil {
						return err
					}
				}
				if tc.Function.Arguments != "" {
					acc.args.WriteString(tc.Function.Arguments)
					if err := emit(llm.StreamEvent{
						Type:           llm.EventToolCallDelta,
						ToolCallID:     acc.id,
						ToolName:       acc.name,
						ArgumentsDelta: tc.Function.Arguments,
					}); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !sawDone && stopReason == "" {
		return nil, fmt.Errorf("openai: stream ended unexpectedly before completion")
	}

	return finalizeChatResponse(thinkingBuf.String(), textBuf.String(), toolAccs, usage, stopReason, emit)
}

func parseChatNonStream(r io.Reader, includeThoughts bool, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	var body struct {
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *chatUsage `json:"usage"`
	}
	if err := json.NewDecoder(r).Decode(&body); err != nil {
		return nil, fmt.Errorf("openai decode response: %w", err)
	}
	if body.Error != nil && body.Error.Message != "" {
		return nil, fmt.Errorf("openai API error: %s", body.Error.Message)
	}

	var (
		thinking   string
		text       string
		stopReason string
		usage      llm.Usage
		toolAccs   = make(map[int]*toolCallAcc)
	)
	if body.Usage != nil {
		usage = llm.Usage{
			InputTokens:     body.Usage.PromptTokens,
			OutputTokens:    body.Usage.CompletionTokens,
			CacheReadTokens: body.Usage.PromptTokensDetails.CachedTokens,
			ThinkingTokens:  body.Usage.CompletionTokensDetails.ReasoningTokens,
		}
		u := usage
		if err := emit(llm.StreamEvent{Type: llm.EventUsage, Usage: &u}); err != nil {
			return nil, err
		}
	}
	if len(body.Choices) > 0 {
		ch := body.Choices[0]
		stopReason = ch.FinishReason
		thinking = ch.Message.ReasoningContent
		if thinking == "" {
			thinking = ch.Message.Reasoning
		}
		if thinking != "" && includeThoughts {
			if err := emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: thinking}); err != nil {
				return nil, err
			}
		}
		text = ch.Message.Content
		if text != "" {
			if err := emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: text}); err != nil {
				return nil, err
			}
		}
		for i, tc := range ch.Message.ToolCalls {
			id := tc.ID
			if id == "" {
				id = randomCallID("call", i)
			}
			acc := &toolCallAcc{id: id, name: tc.Function.Name, started: true}
			acc.args.WriteString(tc.Function.Arguments)
			toolAccs[i] = acc
			if err := emit(llm.StreamEvent{Type: llm.EventToolCallStart, ToolCallID: id, ToolName: tc.Function.Name}); err != nil {
				return nil, err
			}
		}
	}

	return finalizeChatResponse(thinking, text, toolAccs, usage, stopReason, emit)
}

func finalizeChatResponse(thinking, text string, toolAccs map[int]*toolCallAcc, usage llm.Usage, stopReason string, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	var parts []llm.ContentPart
	if thinking != "" {
		parts = append(parts, llm.ThinkingPart(thinking, ""))
	}
	if text != "" {
		parts = append(parts, llm.TextPart(text))
	}

	indices := make([]int, 0, len(toolAccs))
	for idx := range toolAccs {
		indices = append(indices, idx)
	}
	slices.Sort(indices)

	for _, idx := range indices {
		acc := toolAccs[idx]
		id := acc.id
		if id == "" {
			id = randomCallID("call", idx)
		}
		rawArgs := strings.TrimSpace(acc.args.String())
		if rawArgs != "" && !llm.IsValidJSONObject(json.RawMessage(rawArgs)) {
			return nil, fmt.Errorf("openai: truncated or invalid JSON arguments for tool %q", acc.name)
		}
		part := llm.ToolCallPart(id, acc.name, json.RawMessage(rawArgs))
		parts = append(parts, part)
		if err := emit(llm.StreamEvent{
			Type:       llm.EventToolCallDone,
			ToolCallID: part.ToolCallID,
			ToolName:   part.ToolName,
			ToolCall:   &part,
		}); err != nil {
			return nil, err
		}
	}

	resp := &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Parts: parts},
		Usage:      usage,
		StopReason: stopReason,
	}
	if err := emit(llm.StreamEvent{Type: llm.EventDone, StopReason: stopReason}); err != nil {
		return nil, err
	}
	return resp, nil
}
