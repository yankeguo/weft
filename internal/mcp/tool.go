package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

const maxExposedToolNameLen = 64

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
}

// NewRemoteTool builds a tools.Tool wrapper for a discovered MCP ToolSpec.
func NewRemoteTool(client *Client, spec ToolSpec) *RemoteTool {
	cfg := client.Config()
	mutating := true
	switch cfg.EffectiveApproval() {
	case config.MCPApprovalNever:
		mutating = false
	case config.MCPApprovalAlways:
		mutating = true
	default: // ask: trust explicit readOnlyHint=true, otherwise require approval
		if spec.Annotations != nil && spec.Annotations.ReadOnlyHint != nil && *spec.Annotations.ReadOnlyHint {
			mutating = false
		}
	}

	return &RemoteTool{
		exposedName: ExposedToolName(cfg.Name, spec.Name),
		serverName:  cfg.Name,
		spec:        spec,
		client:      client,
		mutating:    mutating,
		params:      normalizeInputSchema(spec.InputSchema),
	}
}

func normalizeInputSchema(raw json.RawMessage) json.RawMessage {
	safe := llm.SafeJSONArgs(raw)
	var obj map[string]any
	if err := json.Unmarshal(safe, &obj); err != nil || obj == nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	if _, hasType := obj["type"]; !hasType {
		obj["type"] = "object"
	}
	if _, hasProps := obj["properties"]; !hasProps {
		obj["properties"] = map[string]any{}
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
	if compact != "" && compact != "{}" {
		preview := compact
		if runes := []rune(preview); len(runes) > 90 {
			preview = string(runes[:90]) + "..."
		}
		summary += " " + preview
	}
	var pretty any
	if err := json.Unmarshal([]byte(compact), &pretty); err == nil {
		if indented, err := json.MarshalIndent(pretty, "", "  "); err == nil && string(indented) != "{}" {
			return summary, string(indented)
		}
	}
	return summary, compact
}

func (t *RemoteTool) Execute(ctx context.Context, ectx *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	callRes, err := t.client.CallTool(ctx, t.spec.Name, args)
	if err != nil {
		if ctx.Err() != nil {
			return tools.ErrorResult("[mcp tool interrupted]"), ctx.Err()
		}
		return tools.ErrorResult(fmt.Sprintf("mcp:%s/%s failed: %v", t.serverName, t.spec.Name, err)), nil
	}

	visionOK := ectx != nil && ectx.Model != nil && ectx.Model.Vision
	var parts []llm.ContentPart

	for _, item := range callRes.Content {
		switch item.Type {
		case "text":
			if item.Text != "" {
				parts = append(parts, llm.TextPart(item.Text))
			}
		case "image":
			rawImg, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(item.Data))
			if decErr != nil || len(rawImg) == 0 {
				parts = append(parts, llm.TextPart("[MCP returned unreadable image content]"))
				continue
			}
			mimeType := item.MIMEType
			if mimeType == "" {
				mimeType = "image/png"
			}
			ext := ".png"
			switch strings.ToLower(mimeType) {
			case "image/jpeg", "image/jpg":
				ext = ".jpg"
			case "image/webp":
				ext = ".webp"
			case "image/gif":
				ext = ".gif"
			}
			imgPart := llm.ImagePart(mimeType, rawImg, t.spec.Name+ext)
			if visionOK {
				parts = append(parts, imgPart)
			} else {
				parts = append(parts, llm.TextPart(llm.ImagePlaceholder(imgPart)))
			}
		case "resource":
			if item.Resource != nil {
				if item.Resource.Text != "" {
					header := ""
					if item.Resource.URI != "" {
						header = fmt.Sprintf("[resource: %s]\n", item.Resource.URI)
					}
					parts = append(parts, llm.TextPart(header+item.Resource.Text))
				} else if item.Resource.URI != "" {
					parts = append(parts, llm.TextPart(fmt.Sprintf("[binary resource: %s (%s)]", item.Resource.URI, item.Resource.MIMEType)))
				}
			}
		default:
			if item.Text != "" {
				parts = append(parts, llm.TextPart(item.Text))
			}
		}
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
