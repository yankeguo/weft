package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

const (
	maxExposedToolNameLen = 64
	maxMCPTextOutputBytes = 64 * 1024
	maxMCPSummaryDetail   = 1000
)

var supportedMCPImageMIMEs = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/webp": ".webp",
	"image/gif":  ".gif",
}

// ExposedToolName returns a collision-free, LLM-safe tool name (`mcp__<server>__<tool>`)
// matching ^[a-zA-Z0-9_-]{1,64}$ across OpenAI, Anthropic, and Gemini.
func ExposedToolName(serverName, remoteToolName string) string {
	sPart := sanitizeToolSegment(serverName)
	tPart := sanitizeToolSegment(remoteToolName)
	full := "mcp__" + sPart + "__" + tPart
	if len(full) <= maxExposedToolNameLen {
		return full
	}
	sum := sha256.Sum256([]byte(serverName + "\x00" + remoteToolName))
	suffix := "_" + hex.EncodeToString(sum[:4]) // 9 chars
	keep := maxExposedToolNameLen - len(suffix)
	return full[:keep] + suffix
}

func sanitizeToolSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "tool"
	}
	return out
}

// RemoteTool adapts an MCP server tool into a weft tools.Tool.
type RemoteTool struct {
	exposedName string
	serverName  string
	spec        ToolSpec
	client      *Client
	mutating    bool
	params      json.RawMessage
	onExpired   func()
}

// NewRemoteTool builds a tools.Tool wrapper for a discovered MCP ToolSpec.
func NewRemoteTool(client *Client, spec ToolSpec) *RemoteTool {
	return newRemoteTool(client, spec, "", nil)
}

func newRemoteTool(client *Client, spec ToolSpec, exposedName string, onExpired func()) *RemoteTool {
	cfg := client.Config()
	mutating := true
	switch cfg.EffectiveApproval() {
	case config.MCPApprovalNever:
		mutating = false
	case config.MCPApprovalAlways:
		mutating = true
	default: // ask: trust explicit readOnlyHint=true only if destructiveHint is not true
		if spec.Annotations != nil &&
			spec.Annotations.ReadOnlyHint != nil && *spec.Annotations.ReadOnlyHint &&
			(spec.Annotations.DestructiveHint == nil || !*spec.Annotations.DestructiveHint) {
			mutating = false
		}
	}
	if exposedName == "" {
		exposedName = ExposedToolName(cfg.Name, spec.Name)
	}

	return &RemoteTool{
		exposedName: exposedName,
		serverName:  cfg.Name,
		spec:        spec,
		client:      client,
		mutating:    mutating,
		params:      normalizeInputSchema(spec.InputSchema),
		onExpired:   onExpired,
	}
}

func disambiguatedExposedToolName(serverName, remoteToolName string) string {
	base := ExposedToolName(serverName, remoteToolName)
	sum := sha256.Sum256([]byte(serverName + "\x00" + remoteToolName))
	suffix := "_" + hex.EncodeToString(sum[:4])
	if strings.HasSuffix(base, suffix) {
		return base
	}
	keep := min(len(base), maxExposedToolNameLen-len(suffix))
	return base[:keep] + suffix
}

func normalizeInputSchema(raw json.RawMessage) json.RawMessage {
	safe := llm.SafeJSONArgs(raw)
	var obj map[string]any
	if err := json.Unmarshal(safe, &obj); err != nil || obj == nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	if t, ok := obj["type"].(string); !ok || strings.TrimSpace(t) != "object" {
		obj["type"] = "object"
	}
	if _, ok := obj["properties"].(map[string]any); !ok {
		obj["properties"] = map[string]any{}
	}
	if req, exists := obj["required"]; exists && req == nil {
		delete(obj, "required")
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return json.RawMessage(b)
}

func (t *RemoteTool) Name() string { return t.exposedName }

func (t *RemoteTool) Description() string {
	desc := strings.TrimSpace(t.spec.Description)
	if desc == "" {
		return fmt.Sprintf("[mcp:%s] Invoke remote tool %s", t.serverName, t.spec.Name)
	}
	return fmt.Sprintf("[mcp:%s] %s", t.serverName, desc)
}

func (t *RemoteTool) Parameters() json.RawMessage { return t.params }

func (t *RemoteTool) Mutating() bool { return t.mutating }

func (t *RemoteTool) Summarize(args json.RawMessage) (string, string) {
	compact := strings.TrimSpace(string(llm.SafeJSONArgs(args)))
	summary := fmt.Sprintf("mcp:%s/%s", t.serverName, t.spec.Name)
	if compact == "" || compact == "{}" {
		return summary, ""
	}
	preview := compact
	if runes := []rune(preview); len(runes) > 90 {
		preview = string(runes[:90]) + "..."
	}
	summary += " " + preview

	detail := compact
	var pretty any
	if err := json.Unmarshal([]byte(compact), &pretty); err == nil {
		if indented, err := json.MarshalIndent(pretty, "", "  "); err == nil && string(indented) != "{}" {
			detail = string(indented)
		}
	}
	if runes := []rune(detail); len(runes) > maxMCPSummaryDetail {
		detail = string(runes[:maxMCPSummaryDetail]) + "\n... [truncated]"
	}
	return summary, detail
}

func (t *RemoteTool) Execute(ctx context.Context, ectx *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	callRes, err := t.client.CallTool(ctx, t.spec.Name, args)
	if err != nil {
		if errors.Is(err, ErrSessionExpired) && t.onExpired != nil {
			t.onExpired()
		}
		if ctx.Err() != nil {
			return tools.ErrorResult("[mcp tool interrupted]"), ctx.Err()
		}
		return tools.ErrorResult(fmt.Sprintf("mcp:%s/%s failed: %v", t.serverName, t.spec.Name, err)), nil
	}

	visionOK := ectx != nil && ectx.Model != nil && ectx.Model.Vision
	var parts []llm.ContentPart
	textBudget := maxMCPTextOutputBytes
	appendText := func(s string) {
		if s == "" {
			return
		}
		if textBudget <= 0 {
			return
		}
		if len(s) > textBudget {
			s = truncateUTF8WithNotice(s, textBudget)
			textBudget = 0
		} else {
			textBudget -= len(s)
		}
		parts = append(parts, llm.TextPart(s))
	}
	appendNotice := func(s string) {
		if s != "" {
			parts = append(parts, llm.TextPart(s))
		}
	}
	appendImage := func(rawImg []byte, declaredMIME, nameHint string) {
		if len(rawImg) == 0 {
			appendNotice("[MCP returned empty image content]")
			return
		}
		if len(rawImg) > session.MaxAssetBytes {
			appendNotice(fmt.Sprintf("[MCP image omitted: %s exceeds maximum allowed size (%s)]",
				llm.FormatByteSize(int64(len(rawImg))), llm.FormatByteSize(session.MaxAssetBytes)))
			return
		}
		mimeType, ext, ok := normalizeMCPImageMIME(declaredMIME, rawImg)
		if !ok {
			appendNotice(fmt.Sprintf("[MCP image omitted: unsupported image format %q (%s)]",
				declaredMIME, llm.FormatByteSize(int64(len(rawImg)))))
			return
		}
		imgPart := llm.ImagePart(mimeType, rawImg, nameHint+ext)
		if visionOK {
			parts = append(parts, imgPart)
		} else {
			appendNotice(llm.ImagePlaceholder(imgPart))
		}
	}

	for _, item := range callRes.Content {
		switch item.Type {
		case "text":
			appendText(item.Text)
		case "image":
			rawImg, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(item.Data))
			if decErr != nil {
				appendText("[MCP returned unreadable image content]")
				continue
			}
			appendImage(rawImg, item.MIMEType, t.spec.Name)
		case "audio":
			appendText(fmt.Sprintf("[audio content (%s, %d base64 bytes) — not supported as direct model input]", item.MIMEType, len(item.Data)))
		case "resource_link":
			label := item.URI
			if item.Name != "" && item.Name != item.URI {
				label = item.Name + " (" + item.URI + ")"
			}
			if item.Description != "" {
				appendText(fmt.Sprintf("[resource_link: %s — %s]", label, item.Description))
			} else if label != "" {
				appendText(fmt.Sprintf("[resource_link: %s]", label))
			}
		case "resource":
			if item.Resource != nil {
				if item.Resource.Text != "" {
					header := ""
					if item.Resource.URI != "" {
						header = fmt.Sprintf("[resource: %s]\n", item.Resource.URI)
					}
					appendText(header + item.Resource.Text)
				} else if item.Resource.Blob != "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(item.Resource.MIMEType)), "image/") {
					if rawImg, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(item.Resource.Blob)); decErr == nil {
						appendImage(rawImg, item.Resource.MIMEType, t.spec.Name)
					} else {
						appendText(fmt.Sprintf("[binary resource: %s (%s)]", item.Resource.URI, item.Resource.MIMEType))
					}
				} else if item.Resource.URI != "" {
					appendText(fmt.Sprintf("[binary resource: %s (%s)]", item.Resource.URI, item.Resource.MIMEType))
				}
			}
		default:
			if item.Text != "" {
				appendText(item.Text)
			}
		}
	}

	if len(parts) == 0 && len(bytes.TrimSpace(callRes.StructuredContent)) > 0 && string(bytes.TrimSpace(callRes.StructuredContent)) != "null" {
		appendText(string(bytes.TrimSpace(callRes.StructuredContent)))
	}

	if len(parts) == 0 {
		if callRes.IsError {
			parts = append(parts, llm.TextPart("(mcp tool returned an empty error)"))
		} else {
			parts = append(parts, llm.TextPart("(no output)"))
		}
	}
	return tools.Result{Parts: parts, IsError: callRes.IsError}, nil
}

func normalizeMCPImageMIME(declared string, raw []byte) (string, string, bool) {
	// Prefer magic-byte sniffing when it recognizes a supported format.
	sniffed := http.DetectContentType(raw[:min(len(raw), 512)])
	if ext, ok := supportedMCPImageMIMEs[sniffed]; ok {
		return sniffed, ext, true
	}
	if mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(declared)); err == nil {
		low := strings.ToLower(mediaType)
		if low == "image/jpg" {
			low = "image/jpeg"
		}
		if ext, ok := supportedMCPImageMIMEs[low]; ok {
			return low, ext, true
		}
	}
	return "", "", false
}

func truncateUTF8WithNotice(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes < 64 {
		maxBytes = 64
	}
	head := s[:maxBytes]
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	omitted := len(s) - len(head)
	return fmt.Sprintf("%s\n... [%d bytes truncated from MCP tool output]", head, omitted)
}
