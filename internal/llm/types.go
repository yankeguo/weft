package llm

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/yankeguo/weft/internal/config"
)

// Role identifies the speaker of a normalized conversation message.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// PartType discriminates the payload of a ContentPart.
type PartType string

const (
	PartText       PartType = "text"
	PartThinking   PartType = "thinking"
	PartImage      PartType = "image"
	PartToolCall   PartType = "tool_call"
	PartToolResult PartType = "tool_result"
)

// ContentPart represents a single multimodal or structured item within a Message.
type ContentPart struct {
	Type PartType `json:"type"`

	// Text content (PartText)
	Text string `json:"text,omitempty"`

	// Thinking/reasoning content (PartThinking)
	Thinking          string `json:"thinking,omitempty"`
	Signature         string `json:"signature,omitempty"`          // Anthropic signature / Gemini thoughtSignature
	SignatureProvider string `json:"signature_provider,omitempty"` // Originating provider protocol (prevents cross-provider replay errors)
	RedactedData      string `json:"redacted_data,omitempty"`      // Anthropic redacted_thinking payload

	// Image content (PartImage)
	MIMEType  string `json:"mime_type,omitempty"`
	Data      []byte `json:"-"` // In-memory bytes only; persisted as session asset referenced by AssetPath
	AssetPath string `json:"asset_path,omitempty"`
	OrigName  string `json:"orig_name,omitempty"`
	Size      int64  `json:"size,omitempty"`

	// Tool call (PartToolCall) & tool result (PartToolResult)
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	ToolName         string          `json:"tool_name,omitempty"`
	ToolArguments    json.RawMessage `json:"tool_arguments,omitempty"`
	ThoughtSignature string          `json:"thought_signature,omitempty"` // Gemini thoughtSignature attached to functionCall
	ToolResult       []ContentPart   `json:"tool_result,omitempty"`
	IsError          bool            `json:"is_error,omitempty"`
}

func TextPart(text string) ContentPart {
	return ContentPart{Type: PartText, Text: text}
}

func ThinkingPart(thinking, signature string) ContentPart {
	return ContentPart{Type: PartThinking, Thinking: thinking, Signature: signature}
}

func ThinkingPartForProvider(thinking, signature, provider string) ContentPart {
	return ContentPart{
		Type:              PartThinking,
		Thinking:          thinking,
		Signature:         signature,
		SignatureProvider: provider,
	}
}

func ImagePart(mimeType string, data []byte, origName string) ContentPart {
	return ContentPart{
		Type:     PartImage,
		MIMEType: mimeType,
		Data:     data,
		OrigName: origName,
		Size:     int64(len(data)),
	}
}

func ToolCallPart(id, name string, args json.RawMessage) ContentPart {
	return ContentPart{
		Type:          PartToolCall,
		ToolCallID:    id,
		ToolName:      name,
		ToolArguments: SafeJSONArgs(args),
	}
}

func ToolResultPart(toolCallID, toolName string, parts []ContentPart, isErr bool) ContentPart {
	return ContentPart{
		Type:       PartToolResult,
		ToolCallID: toolCallID,
		ToolName:   toolName,
		ToolResult: parts,
		IsError:    isErr,
	}
}

// Message is a normalized conversation turn exchanged across all providers.
type Message struct {
	Role  Role          `json:"role"`
	Parts []ContentPart `json:"parts"`
}

// TextContent concatenates all PartText items in the message.
func (m Message) TextContent() string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Type == PartText {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// ThinkingContent concatenates all non-redacted PartThinking text items in the message.
func (m Message) ThinkingContent() string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Type == PartThinking && p.Thinking != "" {
			b.WriteString(p.Thinking)
		}
	}
	return b.String()
}

// ToolCalls extracts all PartToolCall items in the message.
func (m Message) ToolCalls() []ContentPart {
	var out []ContentPart
	for _, p := range m.Parts {
		if p.Type == PartToolCall {
			out = append(out, p)
		}
	}
	return out
}

// HasImages reports whether this message contains any PartImage directly or in tool results.
func (m Message) HasImages() bool {
	return partsHaveImages(m.Parts)
}

func partsHaveImages(parts []ContentPart) bool {
	for _, p := range parts {
		if p.Type == PartImage {
			return true
		}
		if p.Type == PartToolResult && partsHaveImages(p.ToolResult) {
			return true
		}
	}
	return false
}

// ToolDefinition describes a callable function tool using JSON Schema parameters.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// GenerateRequest carries all inputs for a single LLM inference call.
type GenerateRequest struct {
	Model               *config.ModelConfig
	SystemPrompt        string
	Messages            []Message
	Tools               []ToolDefinition
	ThinkingOverride    *config.ThinkingConfig
	TemperatureOverride *float64
}

// EffectiveThinking resolves the thinking settings taking overrides into account.
func (r *GenerateRequest) EffectiveThinking() config.ThinkingConfig {
	return r.Model.EffectiveThinking(r.ThinkingOverride)
}

// EffectiveTemperature resolves the temperature pointer taking overrides into account.
func (r *GenerateRequest) EffectiveTemperature() *float64 {
	if r.TemperatureOverride != nil {
		return r.TemperatureOverride
	}
	return r.Model.Temperature
}

// Usage tracks token accounting returned by upstream providers.
type Usage struct {
	InputTokens      int `json:"input_tokens,omitempty"`
	OutputTokens     int `json:"output_tokens,omitempty"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	ThinkingTokens   int `json:"thinking_tokens,omitempty"`
}

// Add accumulates another Usage struct into u.
func (u *Usage) Add(other Usage) {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CacheReadTokens += other.CacheReadTokens
	u.CacheWriteTokens += other.CacheWriteTokens
	u.ThinkingTokens += other.ThinkingTokens
}

// StreamEventType classifies incremental streaming notifications.
type StreamEventType string

const (
	EventThinkingDelta StreamEventType = "thinking_delta"
	EventTextDelta     StreamEventType = "text_delta"
	EventToolCallStart StreamEventType = "tool_call_start"
	EventToolCallDelta StreamEventType = "tool_call_delta"
	EventToolCallDone  StreamEventType = "tool_call_done"
	EventUsage         StreamEventType = "usage"
	EventDone          StreamEventType = "done"
)

// StreamEvent is emitted incrementally while streaming a response.
type StreamEvent struct {
	Type           StreamEventType `json:"type"`
	Text           string          `json:"text,omitempty"`
	Thinking       string          `json:"thinking,omitempty"`
	ToolCallID     string          `json:"tool_call_id,omitempty"`
	ToolName       string          `json:"tool_name,omitempty"`
	ArgumentsDelta string          `json:"arguments_delta,omitempty"`
	ToolCall       *ContentPart    `json:"tool_call,omitempty"`
	Usage          *Usage          `json:"usage,omitempty"`
	StopReason     string          `json:"stop_reason,omitempty"`
}

// Response is the final assembled assistant message and metadata from a provider call.
type Response struct {
	Message    Message
	Usage      Usage
	StopReason string
}

// Provider executes normalized generation requests against an upstream model API.
type Provider interface {
	Stream(ctx context.Context, req *GenerateRequest, emit func(StreamEvent) error) (*Response, error)
}
