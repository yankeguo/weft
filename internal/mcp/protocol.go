package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// DefaultProtocolVersion is the MCP protocol version requested during initialize.
// Compatible with Streamable HTTP (2025-03-26+) and backwards-negotiated by 2024-11-05 servers.
const DefaultProtocolVersion = "2025-03-26"

// Transport abstracts MCP JSON-RPC 2.0 message exchange over stdio, sse, or streamable-http.
type Transport interface {
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
	Notify(ctx context.Context, method string, params any) error
	Close() error
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("MCP RPC error %d: %s (%s)", e.Code, e.Message, strings.TrimSpace(string(e.Data)))
	}
	return fmt.Sprintf("MCP RPC error %d: %s", e.Code, e.Message)
}

type rpcIncoming struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcResponsePayload struct {
	result json.RawMessage
	err    error
}

// normalizeIDKey canonicalizes JSON-RPC message IDs (int or string) for map lookup.
func normalizeIDKey(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", false
	}
	var num int64
	if err := json.Unmarshal([]byte(trimmed), &num); err == nil {
		return fmt.Sprintf("n:%d", num), true
	}
	var str string
	if err := json.Unmarshal([]byte(trimmed), &str); err == nil {
		return "s:" + str, true
	}
	return "r:" + trimmed, true
}

func intIDKey(id int64) string {
	return fmt.Sprintf("n:%d", id)
}

// ServerInfo describes the remote MCP server returned during initialize.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// InitializeResult captures the server's handshake response.
type InitializeResult struct {
	ProtocolVersion string          `json:"protocolVersion"`
	Capabilities    json.RawMessage `json:"capabilities,omitempty"`
	ServerInfo      ServerInfo      `json:"serverInfo"`
	Instructions    string          `json:"instructions,omitempty"`
}

// ToolAnnotations holds optional MCP behavioral hints for a tool.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// ToolSpec describes a single tool advertised by an MCP server via tools/list.
type ToolSpec struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	InputSchema json.RawMessage  `json:"inputSchema,omitempty"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

type listToolsResult struct {
	Tools      []ToolSpec `json:"tools"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

// EmbeddedResource represents an MCP embedded resource content item.
type EmbeddedResource struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// ContentItem represents a single content block returned by tools/call.
type ContentItem struct {
	Type     string            `json:"type"`
	Text     string            `json:"text,omitempty"`
	Data     string            `json:"data,omitempty"`
	MIMEType string            `json:"mimeType,omitempty"`
	Resource *EmbeddedResource `json:"resource,omitempty"`
}

// CallToolResult is the decoded response from tools/call.
type CallToolResult struct {
	Content []ContentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}
