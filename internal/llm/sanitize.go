package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// SafeJSONArgs ensures tool arguments are always a valid JSON object (defaulting to "{}").
func SafeJSONArgs(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if !IsValidJSONObject(trimmed) {
		return json.RawMessage(`{}`)
	}
	out := make(json.RawMessage, len(trimmed))
	copy(out, trimmed)
	return out
}

// IsValidJSONObject reports whether raw is a syntactically valid JSON object ({...}).
func IsValidJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' && json.Valid(trimmed)
}

// PrepareMessages clones messages and downgrades any PartImage items to text placeholders
// when the target model does not support vision.
func PrepareMessages(messages []Message, visionEnabled bool) []Message {
	out := make([]Message, 0, len(messages))
	for _, m := range messages {
		out = append(out, Message{
			Role:  m.Role,
			Parts: sanitizeParts(m.Parts, visionEnabled),
		})
	}
	return out
}

func sanitizeParts(parts []ContentPart, visionEnabled bool) []ContentPart {
	out := make([]ContentPart, 0, len(parts))
	for _, p := range parts {
		cp := p
		if p.Type == PartImage && !visionEnabled {
			out = append(out, TextPart(ImagePlaceholder(p)))
			continue
		}
		if p.Type == PartToolResult && len(p.ToolResult) > 0 {
			cp.ToolResult = sanitizeParts(p.ToolResult, visionEnabled)
		}
		out = append(out, cp)
	}
	return out
}

// ImagePlaceholder formats a human- and model-readable replacement for omitted images.
func ImagePlaceholder(p ContentPart) string {
	name := p.OrigName
	if name == "" {
		name = p.AssetPath
	}
	if name == "" {
		name = "image"
	}
	var details []string
	if p.MIMEType != "" {
		details = append(details, p.MIMEType)
	}
	if p.Size > 0 {
		details = append(details, FormatByteSize(p.Size))
	}
	if len(details) > 0 {
		return fmt.Sprintf("[Image omitted: %s (%s) — current model does not support vision]", name, strings.Join(details, ", "))
	}
	return fmt.Sprintf("[Image omitted: %s — current model does not support vision]", name)
}

// FormatByteSize returns a compact human-readable byte size.
func FormatByteSize(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%dB", n)
	}
}
