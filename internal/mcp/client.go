package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/sandbox"
)

// ConnectOptions carries runtime dependencies needed to start or connect an MCP server.
type ConnectOptions struct {
	HTTPClient *http.Client
	Isolation  *sandbox.UserIsolation
	WorkDir    string
	ClientName string
	ClientVer  string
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

	connectCtx, cancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
	defer cancel()

	var (
		tr  Transport
		err error
	)
	switch cfg.Transport {
	case config.MCPTransportStdio:
		tr, err = newStdioTransport(cfg, opts.Isolation, opts.WorkDir)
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
		_ = json.Unmarshal(rawInit, &c.initRes)
	}

	// Per MCP spec, send notifications/initialized after initialize completes.
	_ = tr.Notify(connectCtx, "notifications/initialized", map[string]any{})

	listed, err := c.fetchAllTools(connectCtx)
	if err != nil {
		_ = tr.Close()
		return nil, fmt.Errorf("mcp server %q: tools/list failed: %w", cfg.Name, err)
	}
	c.tools = listed
	return c, nil
}

func (c *Client) fetchAllTools(ctx context.Context) ([]ToolSpec, error) {
	const maxPages = 50
	var all []ToolSpec
	cursor := ""
	for range maxPages {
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
		if page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	return all, nil
}

// Config returns the underlying MCP server configuration.
func (c *Client) Config() *config.MCPServerConfig { return c.cfg }

// InitResult returns the server's handshake metadata (serverInfo, protocolVersion, instructions).
func (c *Client) InitResult() InitializeResult { return c.initRes }

// Tools returns the filtered list of remote tools advertised by this server.
func (c *Client) Tools() []ToolSpec { return c.tools }

// CallTool invokes a remote MCP tool with JSON arguments.
func (c *Client) CallTool(ctx context.Context, remoteName string, args json.RawMessage) (*CallToolResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, c.cfg.EffectiveTimeout())
	defer cancel()

	var argObj any = map[string]any{}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &argObj); err != nil || argObj == nil {
			argObj = map[string]any{}
		}
	}

	raw, err := c.transport.Call(callCtx, "tools/call", map[string]any{
		"name":      remoteName,
		"arguments": argObj,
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
