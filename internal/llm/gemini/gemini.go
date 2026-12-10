package gemini

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
)

// Provider implements the Google Gemini generateContent / streamGenerateContent API.
type Provider struct {
	Client *http.Client
}

// NewProvider creates a Google Gemini provider.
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
		return nil, fmt.Errorf("gemini marshal request: %w", err)
	}

	defaults := make(map[string]string, 1)
	if req.Model.APIKey != "" {
		defaults["x-goog-api-key"] = req.Model.APIKey
	}
	headers := llm.BuildHeaders(defaults, req.Model.Headers)

	rawModelID := strings.TrimPrefix(req.Model.EffectiveModelID(), "models/")
	modelID := url.PathEscape(rawModelID)
	action := ":generateContent"
	if req.Model.Streaming {
		action = ":streamGenerateContent?alt=sse"
	}
	endpoint := fmt.Sprintf("%s/models/%s%s", req.Model.EffectiveURL(), modelID, action)

	httpResp, err := llm.DoJSONRequest(ctx, p.Client, config.ProviderGemini, http.MethodPost, endpoint, headers, bodyBytes)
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

	type wireTurn struct {
		role  string
		parts []map[string]any
	}
	var turns []wireTurn
	appendParts := func(role string, parts []map[string]any) {
		if len(parts) == 0 {
			return
		}
		if len(turns) > 0 && turns[len(turns)-1].role == role {
			turns[len(turns)-1].parts = append(turns[len(turns)-1].parts, parts...)
			return
		}
		turns = append(turns, wireTurn{role: role, parts: parts})
	}

	for _, msg := range msgs {
		switch msg.Role {
		case llm.RoleUser:
			var parts []map[string]any
			for _, p := range msg.Parts {
				switch p.Type {
				case llm.PartText:
					if p.Text != "" {
						parts = append(parts, map[string]any{"text": p.Text})
					}
				case llm.PartImage:
					parts = append(parts, geminiImagePart(p))
				}
			}
			appendParts("user", parts)
		case llm.RoleAssistant:
			var parts []map[string]any
			for _, p := range msg.Parts {
				switch p.Type {
				case llm.PartThinking:
					if p.SignatureProvider != "" && p.SignatureProvider != config.ProviderGemini {
						continue
					}
					if p.Signature != "" {
						tp := map[string]any{
							"thought":          true,
							"text":             p.Thinking,
							"thoughtSignature": p.Signature,
						}
						parts = append(parts, tp)
					}
				case llm.PartText:
					if p.Text != "" {
						parts = append(parts, map[string]any{"text": p.Text})
					}
				case llm.PartToolCall:
					var args any
					_ = json.Unmarshal(llm.SafeJSONArgs(p.ToolArguments), &args)
					if args == nil {
						args = map[string]any{}
					}
					fp := map[string]any{
						"functionCall": map[string]any{
							"name": p.ToolName,
							"args": args,
						},
					}
					if p.ThoughtSignature != "" {
						fp["thoughtSignature"] = p.ThoughtSignature
					}
					parts = append(parts, fp)
				}
			}
			appendParts("model", parts)
		case llm.RoleTool:
			var parts []map[string]any
			for _, p := range msg.Parts {
				if p.Type != llm.PartToolResult {
					continue
				}
				var texts []string
				var images []map[string]any
				for _, rp := range p.ToolResult {
					switch rp.Type {
					case llm.PartText:
						texts = append(texts, rp.Text)
					case llm.PartImage:
						images = append(images, geminiImagePart(rp))
					}
				}
				respObj := map[string]any{"result": strings.Join(texts, "\n")}
				if p.IsError {
					respObj = map[string]any{"error": strings.Join(texts, "\n")}
				}
				parts = append(parts, map[string]any{
					"functionResponse": map[string]any{
						"name":     p.ToolName,
						"response": respObj,
					},
				})
				parts = append(parts, images...)
			}
			appendParts("user", parts)
		}
	}

	contents := make([]map[string]any, 0, len(turns))
	for _, turn := range turns {
		contents = append(contents, map[string]any{
			"role":  turn.role,
			"parts": turn.parts,
		})
	}

	payload := map[string]any{
		"contents": contents,
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{
				{"text": req.SystemPrompt},
			},
		}
	}

	genCfg := map[string]any{}
	if m.MaxTokens > 0 {
		genCfg["maxOutputTokens"] = m.MaxTokens
	}
	if temp := req.EffectiveTemperature(); temp != nil {
		genCfg["temperature"] = *temp
	}
	if m.TopP != nil {
		genCfg["topP"] = *m.TopP
	}
	if len(m.Stop) > 0 {
		genCfg["stopSequences"] = m.Stop
	}

	thinking := req.EffectiveThinking()
	if thinking.Enabled {
		tc := map[string]any{
			"includeThoughts": thinking.ShouldIncludeThoughts(),
		}
		if thinking.BudgetTokens > 0 {
			tc["thinkingBudget"] = thinking.BudgetTokens
		} else if lvl := mapGeminiThinkingLevel(thinking.Effort); lvl != "" {
			tc["thinkingLevel"] = lvl
		}
		genCfg["thinkingConfig"] = tc
	} else if thinking.Explicit {
		genCfg["thinkingConfig"] = map[string]any{
			"thinkingBudget": 0,
		}
	}

	if len(genCfg) > 0 {
		payload["generationConfig"] = genCfg
	}

	if m.Tools && len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  sanitizeGeminiSchema(t.Parameters),
			})
		}
		payload["tools"] = []map[string]any{
			{"functionDeclarations": decls},
		}
	}

	if len(m.ExtraBody) > 0 {
		payload = llm.MergeExtraBody(payload, m.ExtraBody)
	}
	return payload
}

func mapGeminiThinkingLevel(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case config.EffortMinimal:
		return "MINIMAL"
	case config.EffortLow:
		return "LOW"
	case config.EffortMedium:
		return "MEDIUM"
	case config.EffortHigh, config.EffortXHigh, config.EffortMax:
		return "HIGH"
	default:
		return ""
	}
}

func geminiImagePart(p llm.ContentPart) map[string]any {
	mime := p.MIMEType
	if mime == "" {
		mime = "image/png"
	}
	return map[string]any{
		"inlineData": map[string]any{
			"mimeType": mime,
			"data":     base64.StdEncoding.EncodeToString(p.Data),
		},
	}
}

func sanitizeGeminiSchema(raw json.RawMessage) any {
	var root map[string]any
	if err := json.Unmarshal(llm.SafeJSONArgs(raw), &root); err != nil || root == nil {
		return map[string]any{"type": "object"}
	}
	defs := collectSchemaDefs(root)
	cleaned := cleanSchemaNode(root, defs, map[string]bool{})
	if m, ok := cleaned.(map[string]any); ok {
		if _, hasType := m["type"]; !hasType {
			m["type"] = "object"
		}
		return m
	}
	return map[string]any{"type": "object"}
}

func collectSchemaDefs(root map[string]any) map[string]any {
	defs := make(map[string]any)
	for _, key := range []string{"$defs", "definitions"} {
		if sub, ok := root[key].(map[string]any); ok {
			for name, val := range sub {
				defs["#/"+key+"/"+name] = val
			}
		}
	}
	return defs
}

func cleanSchemaNode(v any, defs map[string]any, visiting map[string]bool) any {
	switch node := v.(type) {
	case map[string]any:
		// Dereference local $ref (#/$defs/... or #/definitions/...) when available.
		if ref, ok := node["$ref"].(string); ok && ref != "" {
			if target, found := defs[ref]; found && !visiting[ref] {
				visiting[ref] = true
				resolved := cleanSchemaNode(target, defs, visiting)
				delete(visiting, ref)
				if rm, ok := resolved.(map[string]any); ok {
					// Preserve sibling description if provided alongside $ref.
					if desc, hasDesc := node["description"]; hasDesc {
						if _, has := rm["description"]; !has {
							rm["description"] = desc
						}
					}
					return rm
				}
				return resolved
			}
			// Unresolvable or cyclic $ref: degrade gracefully to generic object.
			fallback := map[string]any{"type": "object"}
			if desc, ok := node["description"]; ok {
				fallback["description"] = desc
			}
			return fallback
		}

		// Collapse nullable anyOf / oneOf patterns (common in Pydantic/FastMCP/Zod schemas),
		// e.g. {"anyOf": [{"type": "string"}, {"type": "null"}]} -> {"type": "string", "nullable": true}.
		for _, unionKey := range []string{"anyOf", "oneOf"} {
			if rawUnion, ok := node[unionKey].([]any); ok && len(rawUnion) > 0 {
				var nonNull []map[string]any
				sawNull := false
				for _, branch := range rawUnion {
					bm, ok := branch.(map[string]any)
					if !ok {
						continue
					}
					if t, _ := bm["type"].(string); t == "null" {
						sawNull = true
						continue
					}
					if cleaned, ok := cleanSchemaNode(bm, defs, visiting).(map[string]any); ok {
						nonNull = append(nonNull, cleaned)
					}
				}
				if len(nonNull) == 1 {
					merged := make(map[string]any, len(nonNull[0])+2)
					for k, val := range nonNull[0] {
						merged[k] = val
					}
					if sawNull {
						merged["nullable"] = true
					}
					if desc, ok := node["description"]; ok {
						if _, has := merged["description"]; !has {
							merged["description"] = desc
						}
					}
					return merged
				}
			}
		}

		out := make(map[string]any, len(node))
		for k, val := range node {
			switch k {
			case "$schema", "$id", "$defs", "definitions", "additionalProperties",
				"default", "title", "examples", "exclusiveMinimum", "exclusiveMaximum",
				"patternProperties", "propertyNames", "unevaluatedProperties", "contentEncoding":
				continue
			case "const":
				if _, hasEnum := out["enum"]; !hasEnum {
					out["enum"] = []any{val}
				}
				continue
			case "type":
				// Handle JSON Schema type arrays like ["string", "null"].
				if arr, ok := val.([]any); ok {
					var chosen string
					nullable := false
					for _, elem := range arr {
						if s, ok := elem.(string); ok {
							if s == "null" {
								nullable = true
							} else if chosen == "" {
								chosen = s
							}
						}
					}
					if chosen != "" {
						out["type"] = chosen
					}
					if nullable {
						out["nullable"] = true
					}
					continue
				}
				out["type"] = val
			case "properties":
				// Preserve exact property keys (do not strip user properties named "title" or "default").
				if props, ok := val.(map[string]any); ok {
					cleanProps := make(map[string]any, len(props))
					for pk, pv := range props {
						cleanProps[pk] = cleanSchemaNode(pv, defs, visiting)
					}
					out["properties"] = cleanProps
				}
			default:
				out[k] = cleanSchemaNode(val, defs, visiting)
			}
		}
		return out
	case []any:
		out := make([]any, len(node))
		for i, item := range node {
			out[i] = cleanSchemaNode(item, defs, visiting)
		}
		return out
	default:
		return v
	}
}

func randomGeminiCallID(seq int) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("gemini_call_%d", seq)
	}
	return fmt.Sprintf("gemini_call_%s_%d", hex.EncodeToString(b[:]), seq)
}

type geminiResponse struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
	PromptFeedback *struct {
		BlockReason        string `json:"blockReason"`
		BlockReasonMessage string `json:"blockReasonMessage"`
	} `json:"promptFeedback"`
	Candidates []struct {
		FinishReason string `json:"finishReason"`
		Content      struct {
			Parts []struct {
				Text             string `json:"text"`
				Thought          bool   `json:"thought"`
				ThoughtSignature string `json:"thoughtSignature"`
				FunctionCall     *struct {
					ID   string          `json:"id"`
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
		ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
}

func parseStream(ctx context.Context, r io.Reader, includeThoughts bool, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	acc := &geminiAccumulator{includeThoughts: includeThoughts}
	sawDone := false

	err := llm.ReadSSE(ctx, r, func(ev llm.SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			sawDone = true
			return nil
		}
		var chunk geminiResponse
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("gemini decode chunk: %w", err)
		}
		return acc.consume(&chunk, emit)
	})
	if err != nil {
		return nil, err
	}
	if !sawDone && acc.stopReason == "" {
		return nil, fmt.Errorf("gemini: stream ended unexpectedly before completion")
	}
	return acc.finish(emit)
}

func parseNonStream(r io.Reader, includeThoughts bool, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	var resp geminiResponse
	if err := json.NewDecoder(r).Decode(&resp); err != nil {
		return nil, fmt.Errorf("gemini decode response: %w", err)
	}
	acc := &geminiAccumulator{includeThoughts: includeThoughts}
	if err := acc.consume(&resp, emit); err != nil {
		return nil, err
	}
	return acc.finish(emit)
}

type geminiAccumulator struct {
	includeThoughts bool
	thinkingBuf     strings.Builder
	thinkingSig     string
	textBuf         strings.Builder
	toolCalls       []llm.ContentPart
	usage           llm.Usage
	stopReason      string
}

func (a *geminiAccumulator) consume(chunk *geminiResponse, emit func(llm.StreamEvent) error) error {
	if chunk.Error != nil && chunk.Error.Message != "" {
		return fmt.Errorf("gemini stream error: %s", chunk.Error.Message)
	}
	if chunk.UsageMetadata != nil {
		a.usage = llm.Usage{
			InputTokens:     chunk.UsageMetadata.PromptTokenCount,
			OutputTokens:    chunk.UsageMetadata.CandidatesTokenCount,
			CacheReadTokens: chunk.UsageMetadata.CachedContentTokenCount,
			ThinkingTokens:  chunk.UsageMetadata.ThoughtsTokenCount,
		}
	}
	if len(chunk.Candidates) == 0 {
		if chunk.PromptFeedback != nil && chunk.PromptFeedback.BlockReason != "" {
			msg := chunk.PromptFeedback.BlockReason
			if chunk.PromptFeedback.BlockReasonMessage != "" {
				msg += ": " + chunk.PromptFeedback.BlockReasonMessage
			}
			return fmt.Errorf("gemini prompt blocked (%s)", msg)
		}
		return nil
	}
	cand := chunk.Candidates[0]
	if cand.FinishReason != "" {
		a.stopReason = cand.FinishReason
	}
	for _, p := range cand.Content.Parts {
		if p.Thought {
			if p.ThoughtSignature != "" {
				a.thinkingSig = p.ThoughtSignature
			}
			if p.Text != "" {
				a.thinkingBuf.WriteString(p.Text)
				if a.includeThoughts {
					if err := emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: p.Text}); err != nil {
						return err
					}
				}
			}
			continue
		}
		if p.FunctionCall != nil {
			id := p.FunctionCall.ID
			if id == "" {
				id = randomGeminiCallID(len(a.toolCalls) + 1)
			}
			tc := llm.ToolCallPart(id, p.FunctionCall.Name, p.FunctionCall.Args)
			tc.ThoughtSignature = p.ThoughtSignature
			a.toolCalls = append(a.toolCalls, tc)
			if err := emit(llm.StreamEvent{Type: llm.EventToolCallStart, ToolCallID: tc.ToolCallID, ToolName: tc.ToolName}); err != nil {
				return err
			}
			if err := emit(llm.StreamEvent{Type: llm.EventToolCallDone, ToolCallID: tc.ToolCallID, ToolName: tc.ToolName, ToolCall: &tc}); err != nil {
				return err
			}
			continue
		}
		// Gemini 2.5/3 may attach a trailing thoughtSignature to text or empty parts.
		if p.ThoughtSignature != "" {
			a.thinkingSig = p.ThoughtSignature
		}
		if p.Text != "" {
			a.textBuf.WriteString(p.Text)
			if err := emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: p.Text}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *geminiAccumulator) finish(emit func(llm.StreamEvent) error) (*llm.Response, error) {
	var parts []llm.ContentPart
	if a.thinkingBuf.Len() > 0 || a.thinkingSig != "" {
		parts = append(parts, llm.ThinkingPartForProvider(a.thinkingBuf.String(), a.thinkingSig, config.ProviderGemini))
	}
	if a.textBuf.Len() > 0 {
		parts = append(parts, llm.TextPart(a.textBuf.String()))
	}
	parts = append(parts, a.toolCalls...)

	u := a.usage
	if err := emit(llm.StreamEvent{Type: llm.EventUsage, Usage: &u}); err != nil {
		return nil, err
	}
	if err := emit(llm.StreamEvent{Type: llm.EventDone, StopReason: a.stopReason}); err != nil {
		return nil, err
	}
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Parts: parts},
		Usage:      a.usage,
		StopReason: a.stopReason,
	}, nil
}
