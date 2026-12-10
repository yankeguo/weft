package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
)

// ResponsesProvider implements the OpenAI Responses API protocol (/responses).
type ResponsesProvider struct {
	Client *http.Client
}

// NewResponsesProvider creates an OpenAI Responses API provider.
func NewResponsesProvider(client *http.Client) *ResponsesProvider {
	if client == nil {
		client = llm.NewHTTPClient()
	}
	return &ResponsesProvider{Client: client}
}

func (p *ResponsesProvider) Stream(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	if emit == nil {
		emit = func(llm.StreamEvent) error { return nil }
	}
	ctx, cancel := context.WithTimeout(ctx, req.Model.EffectiveTimeout())
	defer cancel()

	payload := buildResponsesPayload(req)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("openai-responses marshal request: %w", err)
	}

	headers := buildOpenAIHeaders(req.Model)
	endpoint := req.Model.EffectiveURL() + "/responses"

	httpResp, err := llm.DoJSONRequest(ctx, p.Client, config.ProviderOpenAIResponses, http.MethodPost, endpoint, headers, bodyBytes)
	if err != nil {
		return nil, err
	}
	defer llm.DrainAndClose(httpResp.Body)

	thinking := req.EffectiveThinking()
	if !req.Model.Streaming {
		return parseResponsesNonStream(httpResp.Body, thinking.ShouldIncludeThoughts(), emit)
	}
	return parseResponsesStream(ctx, httpResp.Body, thinking.ShouldIncludeThoughts(), emit)
}

func buildResponsesPayload(req *llm.GenerateRequest) map[string]any {
	m := req.Model
	msgs := llm.PrepareMessages(req.Messages, m.Vision)
	input := make([]map[string]any, 0, len(msgs))

	for _, msg := range msgs {
		switch msg.Role {
		case llm.RoleSystem:
			if txt := msg.TextContent(); txt != "" {
				input = append(input, map[string]any{
					"type": "message",
					"role": "system",
					"content": []map[string]any{
						{"type": "input_text", "text": txt},
					},
				})
			}
		case llm.RoleUser:
			content := make([]map[string]any, 0, len(msg.Parts))
			for _, part := range msg.Parts {
				switch part.Type {
				case llm.PartText:
					if part.Text != "" {
						content = append(content, map[string]any{"type": "input_text", "text": part.Text})
					}
				case llm.PartImage:
					content = append(content, responsesImageBlock(part))
				}
			}
			if len(content) > 0 {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "user",
					"content": content,
				})
			}
		case llm.RoleAssistant:
			if txt := msg.TextContent(); txt != "" {
				input = append(input, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{
						{"type": "output_text", "text": txt},
					},
				})
			}
			for _, tc := range msg.ToolCalls() {
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ToolCallID,
					"name":      tc.ToolName,
					"arguments": string(llm.SafeJSONArgs(tc.ToolArguments)),
				})
			}
		case llm.RoleTool:
			var extraImages []map[string]any
			for _, part := range msg.Parts {
				if part.Type != llm.PartToolResult {
					continue
				}
				var texts []string
				for _, rp := range part.ToolResult {
					switch rp.Type {
					case llm.PartText:
						texts = append(texts, rp.Text)
					case llm.PartImage:
						extraImages = append(extraImages,
							map[string]any{"type": "input_text", "text": fmt.Sprintf("[Image returned by tool %s: %s]", part.ToolName, rp.OrigName)},
							responsesImageBlock(rp),
						)
						texts = append(texts, fmt.Sprintf("[Image %s attached in following user message]", rp.OrigName))
					}
				}
				input = append(input, map[string]any{
					"type":    "function_call_output",
					"call_id": part.ToolCallID,
					"output":  formatOpenAIToolContent(texts, part.IsError),
				})
			}
			if len(extraImages) > 0 {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "user",
					"content": extraImages,
				})
			}
		}
	}

	payload := map[string]any{
		"model":  m.EffectiveModelID(),
		"input":  input,
		"stream": m.Streaming,
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		payload["instructions"] = req.SystemPrompt
	}
	if m.MaxTokens > 0 {
		payload["max_output_tokens"] = m.MaxTokens
	}

	thinking := req.EffectiveThinking()
	reasoningActive := thinking.Enabled && thinking.Effort != "" && thinking.Effort != config.EffortNone
	if thinking.Enabled {
		reasoning := map[string]any{}
		if thinking.Effort != "" && thinking.Effort != config.EffortNone {
			reasoning["effort"] = thinking.Effort
		}
		if thinking.ShouldIncludeThoughts() {
			reasoning["summary"] = "auto"
		}
		if len(reasoning) > 0 {
			payload["reasoning"] = reasoning
		}
	}

	if !(isOfficialOpenAIURL(m.EffectiveURL()) && reasoningActive) {
		if temp := req.EffectiveTemperature(); temp != nil {
			payload["temperature"] = *temp
		}
		if m.TopP != nil {
			payload["top_p"] = *m.TopP
		}
	}

	if m.Tools && len(req.Tools) > 0 {
		wireTools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			wireTools = append(wireTools, map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  json.RawMessage(llm.SafeJSONArgs(t.Parameters)),
			})
		}
		payload["tools"] = wireTools
	}

	if len(m.ExtraBody) > 0 {
		payload = llm.MergeExtraBody(payload, m.ExtraBody)
	}
	return payload
}

func responsesImageBlock(p llm.ContentPart) map[string]any {
	mime := p.MIMEType
	if mime == "" {
		mime = "image/png"
	}
	return map[string]any{
		"type":      "input_image",
		"image_url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(p.Data),
	}
}

type responsesUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (u *responsesUsage) toLLM() llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	return llm.Usage{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: u.InputTokensDetails.CachedTokens,
		ThinkingTokens:  u.OutputTokensDetails.ReasoningTokens,
	}
}

type respFuncAcc struct {
	itemID  string
	callID  string
	name    string
	args    strings.Builder
	started bool
	done    bool
}

func parseResponsesStream(ctx context.Context, r io.Reader, includeThoughts bool, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	var (
		textBuf     strings.Builder
		thinkingBuf strings.Builder
		funcOrder   []string
		funcs       = make(map[string]*respFuncAcc)
		usage       llm.Usage
		stopReason  string
		sawTerminal bool
	)

	err := llm.ReadSSE(ctx, r, func(ev llm.SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			sawTerminal = true
			return nil
		}
		var raw struct {
			Type      string `json:"type"`
			Code      string `json:"code"`
			Message   string `json:"message"`
			Delta     string `json:"delta"`
			ItemID    string `json:"item_id"`
			Arguments string `json:"arguments"`
			Item      *struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"item"`
			Response *struct {
				Status string          `json:"status"`
				Usage  *responsesUsage `json:"usage"`
				Error  *struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			} `json:"response"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &raw); err != nil {
			return fmt.Errorf("openai-responses decode event: %w", err)
		}

		evType := raw.Type
		if evType == "" {
			evType = ev.Event
		}

		switch evType {
		case "response.output_text.delta":
			if raw.Delta != "" {
				textBuf.WriteString(raw.Delta)
				return emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: raw.Delta})
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if raw.Delta != "" {
				thinkingBuf.WriteString(raw.Delta)
				if includeThoughts {
					return emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: raw.Delta})
				}
			}
		case "response.output_item.added":
			if raw.Item != nil && raw.Item.Type == "function_call" {
				key := raw.Item.ID
				if key == "" {
					key = raw.Item.CallID
				}
				if key == "" {
					key = randomCallID("fc", len(funcOrder))
				}
				acc := &respFuncAcc{
					itemID:  key,
					callID:  raw.Item.CallID,
					name:    raw.Item.Name,
					started: true,
				}
				if acc.callID == "" {
					acc.callID = key
				}
				if _, exists := funcs[key]; !exists {
					funcOrder = append(funcOrder, key)
				}
				funcs[key] = acc
				return emit(llm.StreamEvent{
					Type:       llm.EventToolCallStart,
					ToolCallID: acc.callID,
					ToolName:   acc.name,
				})
			}
		case "response.function_call_arguments.delta":
			if acc, ok := funcs[raw.ItemID]; ok && raw.Delta != "" {
				acc.args.WriteString(raw.Delta)
				return emit(llm.StreamEvent{
					Type:           llm.EventToolCallDelta,
					ToolCallID:     acc.callID,
					ToolName:       acc.name,
					ArgumentsDelta: raw.Delta,
				})
			}
		case "response.function_call_arguments.done":
			if acc, ok := funcs[raw.ItemID]; ok {
				if raw.Arguments != "" {
					acc.args.Reset()
					acc.args.WriteString(raw.Arguments)
				}
			}
		case "response.output_item.done":
			if raw.Item != nil && raw.Item.Type == "function_call" {
				key := raw.Item.ID
				if key == "" {
					key = raw.Item.CallID
				}
				if key == "" {
					key = randomCallID("fc", len(funcOrder))
				}
				acc, ok := funcs[key]
				if !ok {
					acc = &respFuncAcc{itemID: key, callID: raw.Item.CallID, name: raw.Item.Name}
					if acc.callID == "" {
						acc.callID = key
					}
					funcOrder = append(funcOrder, key)
					funcs[key] = acc
				}
				if raw.Item.CallID != "" {
					acc.callID = raw.Item.CallID
				}
				if acc.callID == "" {
					acc.callID = key
				}
				if raw.Item.Name != "" {
					acc.name = raw.Item.Name
				}
				if raw.Item.Arguments != "" {
					acc.args.Reset()
					acc.args.WriteString(raw.Item.Arguments)
				}
				if !acc.started {
					acc.started = true
					if err := emit(llm.StreamEvent{
						Type:       llm.EventToolCallStart,
						ToolCallID: acc.callID,
						ToolName:   acc.name,
					}); err != nil {
						return err
					}
				}
				acc.done = true
			}
		case "response.completed", "response.incomplete":
			sawTerminal = true
			if raw.Response != nil {
				stopReason = raw.Response.Status
				if raw.Response.Usage != nil {
					usage = raw.Response.Usage.toLLM()
					u := usage
					return emit(llm.StreamEvent{Type: llm.EventUsage, Usage: &u})
				}
			}
		case "response.failed":
			msg := "response failed"
			if raw.Response != nil && raw.Response.Error != nil && raw.Response.Error.Message != "" {
				msg = raw.Response.Error.Message
				if raw.Response.Error.Code != "" {
					msg = raw.Response.Error.Code + ": " + msg
				}
			}
			return fmt.Errorf("openai-responses: %s", msg)
		case "error":
			msg := "stream error"
			if raw.Error != nil && raw.Error.Message != "" {
				msg = raw.Error.Message
				if raw.Error.Code != "" {
					msg = raw.Error.Code + ": " + msg
				}
			} else if raw.Message != "" {
				msg = raw.Message
				if raw.Code != "" {
					msg = raw.Code + ": " + msg
				}
			}
			return fmt.Errorf("openai-responses: %s", msg)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !sawTerminal {
		return nil, fmt.Errorf("openai-responses: stream ended unexpectedly before completion")
	}

	var parts []llm.ContentPart
	if thinkingBuf.Len() > 0 {
		parts = append(parts, llm.ThinkingPart(thinkingBuf.String(), ""))
	}
	if textBuf.Len() > 0 {
		parts = append(parts, llm.TextPart(textBuf.String()))
	}
	for _, key := range funcOrder {
		acc := funcs[key]
		rawArgs := strings.TrimSpace(acc.args.String())
		if rawArgs != "" && !llm.IsValidJSONObject(json.RawMessage(rawArgs)) {
			return nil, fmt.Errorf("openai-responses: truncated or invalid JSON arguments for tool %q", acc.name)
		}
		part := llm.ToolCallPart(acc.callID, acc.name, json.RawMessage(rawArgs))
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

func parseResponsesNonStream(r io.Reader, includeThoughts bool, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	var body struct {
		Status string `json:"status"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Usage  *responsesUsage `json:"usage"`
		Output []struct {
			ID        string `json:"id"`
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Summary   []struct {
				Text string `json:"text"`
			} `json:"summary"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.NewDecoder(r).Decode(&body); err != nil {
		return nil, fmt.Errorf("openai-responses decode response: %w", err)
	}
	if body.Error != nil && body.Error.Message != "" {
		msg := body.Error.Message
		if body.Error.Code != "" {
			msg = body.Error.Code + ": " + msg
		}
		return nil, fmt.Errorf("openai-responses: %s", msg)
	}
	if body.Status == "failed" {
		return nil, fmt.Errorf("openai-responses: response failed")
	}

	var parts []llm.ContentPart
	for i, item := range body.Output {
		switch item.Type {
		case "reasoning":
			var segs []string
			for _, s := range item.Summary {
				if s.Text != "" {
					segs = append(segs, s.Text)
				}
			}
			for _, c := range item.Content {
				if c.Text != "" {
					segs = append(segs, c.Text)
				}
			}
			if len(segs) > 0 {
				combined := strings.Join(segs, "\n")
				parts = append(parts, llm.ThinkingPart(combined, ""))
				if includeThoughts {
					if err := emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: combined}); err != nil {
						return nil, err
					}
				}
			}
		case "message":
			for _, c := range item.Content {
				if (c.Type == "output_text" || c.Type == "text") && c.Text != "" {
					parts = append(parts, llm.TextPart(c.Text))
					if err := emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: c.Text}); err != nil {
						return nil, err
					}
				}
			}
		case "function_call":
			callID := item.CallID
			if callID == "" {
				callID = item.ID
			}
			if callID == "" {
				callID = randomCallID("fc", i)
			}
			tc := llm.ToolCallPart(callID, item.Name, json.RawMessage(item.Arguments))
			parts = append(parts, tc)
			if err := emit(llm.StreamEvent{Type: llm.EventToolCallStart, ToolCallID: tc.ToolCallID, ToolName: tc.ToolName}); err != nil {
				return nil, err
			}
			if err := emit(llm.StreamEvent{Type: llm.EventToolCallDone, ToolCallID: tc.ToolCallID, ToolName: tc.ToolName, ToolCall: &tc}); err != nil {
				return nil, err
			}
		}
	}

	usage := body.Usage.toLLM()
	if body.Usage != nil {
		u := usage
		if err := emit(llm.StreamEvent{Type: llm.EventUsage, Usage: &u}); err != nil {
			return nil, err
		}
	}
	if err := emit(llm.StreamEvent{Type: llm.EventDone, StopReason: body.Status}); err != nil {
		return nil, err
	}
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Parts: parts},
		Usage:      usage,
		StopReason: body.Status,
	}, nil
}
