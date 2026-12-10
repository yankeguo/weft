package mcp

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/tools"
)

// Manager caches live MCP client connections across turns within a session/CLI run
// and shuts them all down cleanly on Close or configuration reload.
type Manager struct {
	HTTPClient *http.Client
	ClientVer  string

	mu      sync.Mutex
	clients map[string]*Client // keyed by serverName + user + workDir
}

// NewManager creates an empty MCP connection manager.
func NewManager(httpClient *http.Client, clientVer string) *Manager {
	return &Manager{
		HTTPClient: httpClient,
		ClientVer:  clientVer,
		clients:    make(map[string]*Client),
	}
}

func cacheKey(serverName, user, workDir string) string {
	return serverName + "\x00" + user + "\x00" + workDir
}

// PrepareTools connects (or reuses) every enabled MCP server in servers and returns
// the adapted tools.Tool slice along with any server-advertised instructions.
func (m *Manager) PrepareTools(
	ctx context.Context,
	servers []*config.MCPServerConfig,
	iso *sandbox.UserIsolation,
	user, workDir string,
) ([]tools.Tool, map[string]string, error) {
	if len(servers) == 0 {
		return nil, nil, nil
	}

	var (
		out          []tools.Tool
		instructions map[string]string
	)
	for _, cfg := range servers {
		if cfg == nil || !cfg.Enabled {
			continue
		}
		client, err := m.getOrConnect(ctx, cfg, iso, user, workDir)
		if err != nil {
			return nil, nil, err
		}
		for _, spec := range client.Tools() {
			out = append(out, NewRemoteTool(client, spec))
		}
		if ins := client.InitResult().Instructions; ins != "" {
			if instructions == nil {
				instructions = make(map[string]string)
			}
			instructions[cfg.Name] = ins
		}
	}
	return out, instructions, nil
}

func (m *Manager) getOrConnect(
	ctx context.Context,
	cfg *config.MCPServerConfig,
	iso *sandbox.UserIsolation,
	user, workDir string,
) (*Client, error) {
	key := cacheKey(cfg.Name, user, workDir)

	m.mu.Lock()
	if existing, ok := m.clients[key]; ok {
		m.mu.Unlock()
		return existing, nil
	}
	m.mu.Unlock()

	client, err := Connect(ctx, cfg, ConnectOptions{
		HTTPClient: m.HTTPClient,
		Isolation:  iso,
		WorkDir:    workDir,
		ClientName: "weft",
		ClientVer:  m.ClientVer,
	})
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clients == nil {
		m.clients = make(map[string]*Client)
	}
	if existing, ok := m.clients[key]; ok {
		// Another goroutine raced and connected first; close our duplicate cleanly.
		_ = client.Close()
		return existing, nil
	}
	m.clients[key] = client
	return client, nil
}

// Close terminates all active MCP client transports and clears the cache.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	clients := m.clients
	m.clients = make(map[string]*Client)
	m.mu.Unlock()

	var firstErr error
	for _, c := range clients {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ConnectOne opens a standalone one-shot connection (e.g. for `weft mcp tools <name>`).
func ConnectOne(ctx context.Context, cfg *config.MCPServerConfig, opts ConnectOptions) (*Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("mcp server config is required")
	}
	return Connect(ctx, cfg, opts)
}
