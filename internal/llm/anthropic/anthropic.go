package anthropic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
)

const (
	defaultAnthropicVersion   = "2023-06-01"
	defaultAnthropicMaxTokens = 8192
)

// Provider implements the Anthropic Messages API (/v1/messages).
type Provider struct {
	Client *http.Client
}

// NewProvider creates an Anthropic Messages API provider.
func NewProvider(client *http.Client) *Provider {
	if client == nil {
		client = llm.NewHTTPClient()
	}
	return &Provider{Client: client}
}

func (p *Provider) Stream(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	if emit == nil {
		emit = func(llm.StreamEvent) error { return nil }
	}
	ctx, cancel := context.WithTimeout(ctx, req.Model.EffectiveTimeout())
	defer cancel()

	payload := buildPayload(req)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("anthropic marshal request: %w", err)
	}

	defaults := map[string]string{
		"anthropic-version": defaultAnthropicVersion,
	}
	if req.Model.APIKey != "" {
		defaults["x-api-key"] = req.Model.APIKey
	}
	headers := llm.BuildHeaders(defaults, req.Model.Headers)

	baseURL := req.Model.EffectiveURL()
	endpoint := baseURL + "/v1/messages"
	if strings.HasSuffix(baseURL, "/v1") {
		endpoint = baseURL + "/messages"
	}

	httpResp, err := llm.DoJSONRequest(ctx, p.Client, config.ProviderAnthropic, http.MethodPost, endpoint, headers, bodyBytes)
	if err != nil {
		return nil, err
	}
	defer llm.DrainAndClose(httpResp.Body)

	thinking := req.EffectiveThinking()
	if !req.Model.Streaming {
		return parseNonStream(httpResp.Body, thinking.ShouldIncludeThoughts(), emit)
	}
	return parseStream(ctx, httpResp.Body, thinking.ShouldIncludeThoughts(), emit)
}

func buildPayload(req *llm.GenerateRequest) map[string]any {
	m := req.Model
	msgs := llm.PrepareMessages(req.Messages, m.Vision)

	type wireMsg struct {
		role   string
		blocks []map[string]any
	}
	var merged []wireMsg
	appendBlocks := func(role string, blocks []map[string]any) {
		if len(blocks) == 0 {
			return
		}
		if len(merged) > 0 && merged[len(merged)-1].role == role {
			merged[len(merged)-1].blocks = append(merged[len(merged)-1].blocks, blocks...)
			return
		}
		merged = append(merged, wireMsg{role: role, blocks: blocks})
	}

	for _, msg := range msgs {
		switch msg.Role {
		case llm.RoleUser:
			var blocks []map[string]any
			for _, part := range msg.Parts {
				switch part.Type {
				case llm.PartText:
					if part.Text != "" {
						blocks = append(blocks, map[string]any{"type": "text", "text": part.Text})
					}
				case llm.PartImage:
					blocks = append(blocks, anthropicImageBlock(part))
				}
			}
			appendBlocks("user", blocks)
		case llm.RoleAssistant:
			var blocks []map[string]any
			for _, part := range msg.Parts {
				switch part.Type {
				case llm.PartThinking:
					if part.SignatureProvider != "" && part.SignatureProvider != config.ProviderAnthropic {
						continue
					}
					if part.RedactedData != "" {
						blocks = append(blocks, map[string]any{
							"type": "redacted_thinking",
							"data": part.RedactedData,
						})
					} else if part.Signature != "" {
						blocks = append(blocks, map[string]any{
							"type":      "thinking",
							"thinking":  part.Thinking,
							"signature": part.Signature,
						})
					}
				case llm.PartText:
					if part.Text != "" {
						blocks = append(blocks, map[string]any{"type": "text", "text": part.Text})
					}
				case llm.PartToolCall:
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    part.ToolCallID,
						"name":  part.ToolName,
						"input": json.RawMessage(llm.SafeJSONArgs(part.ToolArguments)),
					})
				}
			}
			appendBlocks("assistant", blocks)
		case llm.RoleTool:
			var blocks []map[string]any
			for _, part := range msg.Parts {
				if part.Type != llm.PartToolResult {
					continue
				}
				var resContent []map[string]any
				for _, rp := range part.ToolResult {
					switch rp.Type {
					case llm.PartText:
						resContent = append(resContent, map[string]any{"type": "text", "text": rp.Text})
					case llm.PartImage:
						resContent = append(resContent, anthropicImageBlock(rp))
					}
				}
				if len(resContent) == 0 {
					resContent = append(resContent, map[string]any{"type": "text", "text": ""})
				}
				block := map[string]any{
					"type":        "tool_result",
					"tool_use_id": part.ToolCallID,
					"content":     resContent,
				}
				if part.IsError {
					block["is_error"] = true
				}
				blocks = append(blocks, block)
			}
			appendBlocks("user", blocks)
		}
	}

	wireMessages := make([]map[string]any, 0, len(merged))
	for _, wm := range merged {
		wireMessages = append(wireMessages, map[string]any{
			"role":    wm.role,
			"content": wm.blocks,
		})
	}

	maxTokens := m.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}

	thinking := req.EffectiveThinking()
	if thinking.Enabled && thinking.BudgetTokens > 0 && maxTokens <= thinking.BudgetTokens {
		maxTokens = thinking.BudgetTokens + 4096
	}

	payload := map[string]any{
		"model":      m.EffectiveModelID(),
		"max_tokens": maxTokens,
		"messages":   wireMessages,
		"stream":     m.Streaming,
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		payload["system"] = req.SystemPrompt
	}

	if thinking.Enabled {
		if thinking.BudgetTokens > 0 {
			payload["thinking"] = map[string]any{
				"type":          "enabled",
				"budget_tokens": thinking.BudgetTokens,
			}
		} else {
			payload["thinking"] = map[string]any{
				"type": "adaptive",
			}
			if eff := mapAnthropicEffort(thinking.Effort); eff != "" {
				payload["output_config"] = map[string]any{
					"effort": eff,
				}
			}
		}
	} else {
		// Only send temperature / top_p when thinking is disabled (Anthropic rejects incompatible temperature).
		if temp := req.EffectiveTemperature(); temp != nil {
			payload["temperature"] = *temp
		}
		if m.TopP != nil {
			payload["top_p"] = *m.TopP
		}
	}

	if len(m.Stop) > 0 {
		payload["stop_sequences"] = m.Stop
	}

	if m.Tools && len(req.Tools) > 0 {
		wireTools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			wireTools = append(wireTools, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": json.RawMessage(llm.SafeJSONArgs(t.Parameters)),
			})
		}
		payload["tools"] = wireTools
	}

	if len(m.ExtraBody) > 0 {
		payload = llm.MergeExtraBody(payload, m.ExtraBody)
	}
	return payload
}

func mapAnthropicEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case config.EffortMinimal, config.EffortLow:
		return "low"
	case config.EffortMedium:
		return "medium"
	case config.EffortHigh:
		return "high"
	case config.EffortXHigh, config.EffortMax:
		return "max"
	default:
		return ""
	}
}

func anthropicImageBlock(p llm.ContentPart) map[string]any {
	mime := p.MIMEType
	if mime == "" {
		mime = "image/png"
	}
	return map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": mime,
			"data":       base64.StdEncoding.EncodeToString(p.Data),
		},
	}
}

type blockAcc struct {
	blockType    string
	id           string
	name         string
	text         strings.Builder
	thinking     strings.Builder
	signature    strings.Builder
	redactedData string
	inputJSON    strings.Builder
	startInput   json.RawMessage
	stopped      bool
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	OutputTokensDetails      *struct {
		ThinkingTokens int `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

func mergeAnthropicUsage(dst *llm.Usage, src *anthropicUsage) {
	if src == nil {
		return
	}
	if src.InputTokens > 0 {
		dst.InputTokens = src.InputTokens
	}
	if src.OutputTokens > 0 {
		dst.OutputTokens = src.OutputTokens
	}
	if src.CacheReadInputTokens > 0 {
		dst.CacheReadTokens = src.CacheReadInputTokens
	}
	if src.CacheCreationInputTokens > 0 {
		dst.CacheWriteTokens = src.CacheCreationInputTokens
	}
	if src.OutputTokensDetails != nil && src.OutputTokensDetails.ThinkingTokens > 0 {
		dst.ThinkingTokens = src.OutputTokensDetails.ThinkingTokens
	}
}

func (a *blockAcc) resolvedToolArgs() json.RawMessage {
	if raw := strings.TrimSpace(a.inputJSON.String()); raw != "" {
		return json.RawMessage(raw)
	}
	if len(a.startInput) > 0 {
		return a.startInput
	}
	return json.RawMessage(`{}`)
}

func parseStream(ctx context.Context, r io.Reader, includeThoughts bool, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	var (
		blocks         = make(map[int]*blockAcc)
		usage          llm.Usage
		stopReason     string
		sawMessageStop bool
	)

	err := llm.ReadSSE(ctx, r, func(ev llm.SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		var raw struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message *struct {
				Usage anthropicUsage `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type      string          `json:"type"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				Text      string          `json:"text"`
				Thinking  string          `json:"thinking"`
				Signature string          `json:"signature"`
				Data      string          `json:"data"`
				Input     json.RawMessage `json:"input"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage *anthropicUsage `json:"usage"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &raw); err != nil {
			return fmt.Errorf("anthropic decode event: %w", err)
		}

		evType := raw.Type
		if evType == "" {
			evType = ev.Event
		}

		switch evType {
		case "message_start":
			if raw.Message != nil {
				mergeAnthropicUsage(&usage, &raw.Message.Usage)
			}
		case "content_block_start":
			if raw.ContentBlock != nil {
				cb := raw.ContentBlock
				acc := &blockAcc{
					blockType:    cb.Type,
					id:           cb.ID,
					name:         cb.Name,
					redactedData: cb.Data,
					startInput:   cb.Input,
				}
				if cb.Text != "" {
					acc.text.WriteString(cb.Text)
				}
				if cb.Thinking != "" {
					acc.thinking.WriteString(cb.Thinking)
				}
				if cb.Signature != "" {
					acc.signature.WriteString(cb.Signature)
				}
				blocks[raw.Index] = acc
				if cb.Text != "" {
					if err := emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: cb.Text}); err != nil {
						return err
					}
				}
				if cb.Thinking != "" && includeThoughts {
					if err := emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: cb.Thinking}); err != nil {
						return err
					}
				}
				if cb.Type == "tool_use" {
					return emit(llm.StreamEvent{
						Type:       llm.EventToolCallStart,
						ToolCallID: cb.ID,
						ToolName:   cb.Name,
					})
				}
			}
		case "content_block_delta":
			if raw.Delta == nil {
				return nil
			}
			acc, ok := blocks[raw.Index]
			if !ok {
				acc = &blockAcc{}
				blocks[raw.Index] = acc
			}
			switch raw.Delta.Type {
			case "text_delta":
				if acc.blockType == "" {
					acc.blockType = "text"
				}
				if raw.Delta.Text != "" {
					acc.text.WriteString(raw.Delta.Text)
					return emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: raw.Delta.Text})
				}
			case "thinking_delta":
				if acc.blockType == "" {
					acc.blockType = "thinking"
				}
				if raw.Delta.Thinking != "" {
					acc.thinking.WriteString(raw.Delta.Thinking)
					if includeThoughts {
						return emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: raw.Delta.Thinking})
					}
				}
			case "signature_delta":
				if acc.blockType == "" {
					acc.blockType = "thinking"
				}
				acc.signature.WriteString(raw.Delta.Signature)
			case "input_json_delta":
				if acc.blockType == "" {
					acc.blockType = "tool_use"
				}
				if raw.Delta.PartialJSON != "" {
					acc.inputJSON.WriteString(raw.Delta.PartialJSON)
					return emit(llm.StreamEvent{
						Type:           llm.EventToolCallDelta,
						ToolCallID:     acc.id,
						ToolName:       acc.name,
						ArgumentsDelta: raw.Delta.PartialJSON,
					})
				}
			}
		case "content_block_stop":
			if acc, ok := blocks[raw.Index]; ok {
				acc.stopped = true
				if acc.blockType == "tool_use" {
					rawArgs := acc.resolvedToolArgs()
					if !llm.IsValidJSONObject(rawArgs) {
						return fmt.Errorf("anthropic: invalid JSON arguments for tool %q", acc.name)
					}
					part := llm.ToolCallPart(acc.id, acc.name, rawArgs)
					return emit(llm.StreamEvent{
						Type:       llm.EventToolCallDone,
						ToolCallID: part.ToolCallID,
						ToolName:   part.ToolName,
						ToolCall:   &part,
					})
				}
			}
		case "message_delta":
			if raw.Delta != nil && raw.Delta.StopReason != "" {
				stopReason = raw.Delta.StopReason
			}
			mergeAnthropicUsage(&usage, raw.Usage)
		case "message_stop":
			sawMessageStop = true
		case "error":
			msg := "stream error"
			if raw.Error != nil && raw.Error.Message != "" {
				msg = raw.Error.Message
			}
			return fmt.Errorf("anthropic: %s", msg)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !sawMessageStop && stopReason == "" {
		return nil, fmt.Errorf("anthropic: stream ended unexpectedly before completion")
	}

	indices := make([]int, 0, len(blocks))
	for idx := range blocks {
		indices = append(indices, idx)
	}
	slices.Sort(indices)

	var parts []llm.ContentPart
	for _, idx := range indices {
		acc := blocks[idx]
		switch acc.blockType {
		case "thinking":
			if acc.thinking.Len() > 0 || acc.signature.Len() > 0 {
				parts = append(parts, llm.ThinkingPartForProvider(acc.thinking.String(), acc.signature.String(), config.ProviderAnthropic))
			}
		case "redacted_thinking":
			parts = append(parts, llm.ContentPart{
				Type:              llm.PartThinking,
				SignatureProvider: config.ProviderAnthropic,
				RedactedData:      acc.redactedData,
			})
		case "text":
			if acc.text.Len() > 0 {
				parts = append(parts, llm.TextPart(acc.text.String()))
			}
		case "tool_use":
			if !acc.stopped {
				return nil, fmt.Errorf("anthropic: stream ended before tool_use block %q completed", acc.name)
			}
			rawArgs := acc.resolvedToolArgs()
			if !llm.IsValidJSONObject(rawArgs) {
				return nil, fmt.Errorf("anthropic: truncated or invalid JSON arguments for tool %q", acc.name)
			}
			parts = append(parts, llm.ToolCallPart(acc.id, acc.name, rawArgs))
		}
	}

	u := usage
	if err := emit(llm.StreamEvent{Type: llm.EventUsage, Usage: &u}); err != nil {
		return nil, err
	}
	if err := emit(llm.StreamEvent{Type: llm.EventDone, StopReason: stopReason}); err != nil {
		return nil, err
	}
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Parts: parts},
		Usage:      usage,
		StopReason: stopReason,
	}, nil
}

func parseNonStream(r io.Reader, includeThoughts bool, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	var body struct {
		Type       string `json:"type"`
		StopReason string `json:"stop_reason"`
		Error      *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		Content []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Thinking  string          `json:"thinking"`
			Signature string          `json:"signature"`
			Data      string          `json:"data"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
		} `json:"content"`
		Usage anthropicUsage `json:"usage"`
	}
	if err := json.NewDecoder(r).Decode(&body); err != nil {
		return nil, fmt.Errorf("anthropic decode response: %w", err)
	}
	if body.Type == "error" || body.Error != nil {
		msg := "API error"
		if body.Error != nil && body.Error.Message != "" {
			msg = body.Error.Message
			if body.Error.Type != "" {
				msg = body.Error.Type + ": " + msg
			}
		}
		return nil, fmt.Errorf("anthropic: %s", msg)
	}

	var parts []llm.ContentPart
	for _, blk := range body.Content {
		switch blk.Type {
		case "thinking":
			if blk.Thinking != "" || blk.Signature != "" {
				parts = append(parts, llm.ThinkingPartForProvider(blk.Thinking, blk.Signature, config.ProviderAnthropic))
			}
			if includeThoughts && blk.Thinking != "" {
				if err := emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: blk.Thinking}); err != nil {
					return nil, err
				}
			}
		case "redacted_thinking":
			parts = append(parts, llm.ContentPart{
				Type:              llm.PartThinking,
				SignatureProvider: config.ProviderAnthropic,
				RedactedData:      blk.Data,
			})
		case "text":
			if blk.Text != "" {
				parts = append(parts, llm.TextPart(blk.Text))
				if err := emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: blk.Text}); err != nil {
					return nil, err
				}
			}
		case "tool_use":
			tc := llm.ToolCallPart(blk.ID, blk.Name, blk.Input)
			parts = append(parts, tc)
			if err := emit(llm.StreamEvent{Type: llm.EventToolCallStart, ToolCallID: tc.ToolCallID, ToolName: tc.ToolName}); err != nil {
				return nil, err
			}
			if err := emit(llm.StreamEvent{Type: llm.EventToolCallDone, ToolCallID: tc.ToolCallID, ToolName: tc.ToolName, ToolCall: &tc}); err != nil {
				return nil, err
			}
		}
	}

	var usage llm.Usage
	mergeAnthropicUsage(&usage, &body.Usage)
	u := usage
	if err := emit(llm.StreamEvent{Type: llm.EventUsage, Usage: &u}); err != nil {
		return nil, err
	}
	if err := emit(llm.StreamEvent{Type: llm.EventDone, StopReason: body.StopReason}); err != nil {
		return nil, err
	}
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Parts: parts},
		Usage:      usage,
		StopReason: body.StopReason,
	}, nil
}
