package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
)

// ConnectOptions carries runtime dependencies needed to start or connect an MCP server.
type ConnectOptions struct {
	HTTPClient      *http.Client
	Isolation       *sandbox.UserIsolation
	WorkDir         string
	ClientName      string
	ClientVer       string
	UserEnv         map[string]string
	SystemEnvLookup func(string) (string, bool)
}

// Client manages an active MCP session against a single configured server.
type Client struct {
	cfg       *config.MCPServerConfig
	transport Transport
	initRes   InitializeResult
	tools     []ToolSpec
}

// Connect opens the configured transport, runs the MCP initialize handshake,
// sends notifications/initialized, and lists all permitted tools (with pagination).
func Connect(ctx context.Context, cfg *config.MCPServerConfig, opts ConnectOptions) (*Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("mcp server config is nil")
	}

	if len(cfg.UserEnv) > 0 && (len(opts.UserEnv) > 0 || opts.SystemEnvLookup != nil) {
		resolved, missingReq := cfg.ResolveForUser(opts.UserEnv, opts.SystemEnvLookup)
		if len(missingReq) > 0 {
			return nil, formatMissingUserEnvError(cfg.Name, missingReq)
		}
		cfg = resolved
	}

	connectCtx, cancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
	defer cancel()

	var (
		tr  Transport
		err error
	)
	switch cfg.Transport {
	case config.MCPTransportStdio:
		// Never leak unrelated user env vars (e.g. skill tokens) or WEFT_BASH_ENV_PASS
		// to stdio MCP subprocesses; cfg.Env already contains this server's resolved env + declared user_env.
		tr, err = newStdioTransport(cfg, opts.Isolation.WithoutUserEnv(), opts.WorkDir)
	case config.MCPTransportSSE:
		tr, err = newSSETransport(connectCtx, cfg, opts.HTTPClient)
	case config.MCPTransportStreamableHTTP:
		tr, err = newStreamableHTTPTransport(cfg, opts.HTTPClient)
	default:
		return nil, fmt.Errorf("mcp server %q: unsupported transport %q", cfg.Name, cfg.Transport)
	}
	if err != nil {
		return nil, err
	}

	c := &Client{
		cfg:       cfg,
		transport: tr,
	}

	clientName := opts.ClientName
	if clientName == "" {
		clientName = "weft"
	}
	clientVer := opts.ClientVer
	if clientVer == "" {
		clientVer = "0.1.0"
	}

	rawInit, err := tr.Call(connectCtx, "initialize", map[string]any{
		"protocolVersion": DefaultProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    clientName,
			"version": clientVer,
		},
	})
	if err != nil {
		_ = tr.Close()
		return nil, fmt.Errorf("mcp server %q: initialize failed: %w", cfg.Name, err)
	}
	if len(rawInit) > 0 {
		if err := json.Unmarshal(rawInit, &c.initRes); err != nil {
			_ = tr.Close()
			return nil, fmt.Errorf("mcp server %q: decode initialize result: %w", cfg.Name, err)
		}
	}

	// Per MCP spec, send notifications/initialized after initialize completes.
	if err := tr.Notify(connectCtx, "notifications/initialized", nil); err != nil {
		_ = tr.Close()
		return nil, fmt.Errorf("mcp server %q: notifications/initialized failed: %w", cfg.Name, err)
	}

	listed, err := c.fetchAllTools(connectCtx)
	if err != nil {
		// If server advertised capabilities without tools and returned -32601 Method not found,
		// treat as 0 tools rather than failing the connection.
		var rErr *rpcError
		if errors.As(err, &rErr) && rErr.Code == -32601 && !serverAdvertisesTools(c.initRes.Capabilities) {
			c.tools = nil
			return c, nil
		}
		_ = tr.Close()
		return nil, fmt.Errorf("mcp server %q: tools/list failed: %w", cfg.Name, err)
	}
	c.tools = listed
	return c, nil
}

func serverAdvertisesTools(rawCaps json.RawMessage) bool {
	if len(rawCaps) == 0 {
		return false
	}
	var caps map[string]json.RawMessage
	if err := json.Unmarshal(rawCaps, &caps); err != nil {
		return false
	}
	raw, ok := caps["tools"]
	return ok && len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null"
}

func (c *Client) fetchAllTools(ctx context.Context) ([]ToolSpec, error) {
	const maxPages = 50
	var all []ToolSpec
	cursor := ""
	seenCursors := make(map[string]bool)
	for pageNum := range maxPages {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		} else {
			params = map[string]any{}
		}
		raw, err := c.transport.Call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var page listToolsResult
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("decode tools/list: %w", err)
		}
		for _, spec := range page.Tools {
			if c.cfg.AllowsTool(spec.Name) {
				all = append(all, spec)
			}
		}
		if page.NextCursor == "" {
			return all, nil
		}
		if page.NextCursor == cursor || seenCursors[page.NextCursor] {
			return all, nil
		}
		seenCursors[page.NextCursor] = true
		cursor = page.NextCursor
		if pageNum == maxPages-1 {
			return nil, fmt.Errorf("tools/list pagination exceeded maximum of %d pages", maxPages)
		}
	}
	return all, nil
}

// Config returns the underlying MCP server configuration.
func (c *Client) Config() *config.MCPServerConfig { return c.cfg }

// InitResult returns the server's handshake metadata (serverInfo, protocolVersion, instructions).
func (c *Client) InitResult() InitializeResult { return c.initRes }

// Tools returns the filtered list of remote tools advertised by this server.
func (c *Client) Tools() []ToolSpec { return c.tools }

// Alive reports whether the underlying transport connection is still open and healthy.
func (c *Client) Alive() bool {
	if c == nil || c.transport == nil {
		return false
	}
	return c.transport.Alive()
}

// CallTool invokes a remote MCP tool with JSON object arguments (preserving exact numeric precision).
func (c *Client) CallTool(ctx context.Context, remoteName string, args json.RawMessage) (*CallToolResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, c.cfg.EffectiveTimeout())
	defer cancel()

	trimmed := bytes.TrimSpace(args)
	var argRaw json.RawMessage
	if len(trimmed) == 0 {
		argRaw = json.RawMessage(`{}`)
	} else {
		if !llm.IsValidJSONObject(trimmed) {
			return nil, fmt.Errorf("invalid arguments for tool %q: expected JSON object", remoteName)
		}
		argRaw = trimmed
	}

	raw, err := c.transport.Call(callCtx, "tools/call", map[string]any{
		"name":      remoteName,
		"arguments": argRaw,
	})
	if err != nil {
		return nil, err
	}
	var res CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decode tools/call result: %w", err)
	}
	return &res, nil
}

// Close shuts down the underlying MCP transport cleanly.
func (c *Client) Close() error {
	if c == nil || c.transport == nil {
		return nil
	}
	return c.transport.Close()
}

func formatMissingUserEnvError(serverName string, missingReq []config.UserEnvSpec) error {
	parts := make([]string, 0, len(missingReq))
	for _, spec := range missingReq {
		if spec.Hint != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", spec.Name, spec.Hint))
		} else {
			parts = append(parts, spec.Name)
		}
	}
	return fmt.Errorf(
		"mcp server %q requires per-user environment variable(s): %s; configure via `weft env set <KEY> <VALUE>` or `/set <KEY> <VALUE>`",
		serverName, strings.Join(parts, "; "),
	)
}
