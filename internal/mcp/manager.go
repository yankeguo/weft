package mcp

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/tools"
)

type managedClient struct {
	serverName     string
	client         *Client
	scope          string // config.MCPScopeUser | config.MCPScopeSession
	user           string
	sessionID      string
	envFingerprint string
}

// PrepareResult bundles resolved MCP tools, server instructions, any servers
// deferred because required per-user environment variables are not yet set,
// and per-server connection errors isolated from healthy servers.
type PrepareResult struct {
	Tools          []tools.Tool
	Instructions   map[string]string
	UnavailableMCP map[string][]config.UserEnvSpec
	Failed         map[string]error
}

type connectFlight struct {
	done           chan struct{}
	serverName     string
	scope          string
	user           string
	sessionID      string
	envFingerprint string
	invalidated    atomic.Bool
	client         *Client
	err            error
}

// ServerStatus captures live runtime state for a cached MCP server connection.
type ServerStatus struct {
	Name         string
	Connected    bool
	ToolCount    int
	ServerInfo   ServerInfo
	Instructions string
}

// Manager caches live MCP client connections across turns according to each
// server's configured scope ("user" by default, or "session" for stateful MCP
// servers) and shuts them down cleanly on session switch, reload, or Close.
type Manager struct {
	HTTPClient *http.Client
	ClientVer  string

	mu         sync.Mutex
	clients    map[string]*managedClient
	inFlight   map[string]*connectFlight
	generation uint64
}

// NewManager creates an empty MCP connection manager.
func NewManager(httpClient *http.Client, clientVer string) *Manager {
	return &Manager{
		HTTPClient: httpClient,
		ClientVer:  clientVer,
		clients:    make(map[string]*managedClient),
		inFlight:   make(map[string]*connectFlight),
	}
}

func cacheKey(cfg *config.MCPServerConfig, user, sessionID, workDir string) string {
	scope := cfg.EffectiveScope()
	if scope == config.MCPScopeSession {
		return "session\x00" + cfg.Name + "\x00" + user + "\x00" + sessionID + "\x00" + workDir
	}
	return "user\x00" + cfg.Name + "\x00" + user + "\x00" + workDir
}

// PrepareTools connects (or reuses) every enabled MCP server in servers concurrently
// and returns the adapted tools.Tool slice (in deterministic server order with
// collision disambiguation) along with any server-advertised instructions.
// For backward compatibility, if any server fails to connect, PrepareTools returns the first error.
func (m *Manager) PrepareTools(
	ctx context.Context,
	servers []*config.MCPServerConfig,
	iso *sandbox.UserIsolation,
	user, sessionID, workDir string,
) ([]tools.Tool, map[string]string, error) {
	res, err := m.PrepareToolsWithEnv(ctx, servers, iso, user, sessionID, workDir, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	if res == nil {
		return nil, nil, nil
	}
	if len(res.Failed) > 0 {
		for _, cfg := range servers {
			if cfg != nil {
				if ferr, ok := res.Failed[cfg.Name]; ok {
					return nil, nil, ferr
				}
			}
		}
		for _, ferr := range res.Failed {
			return nil, nil, ferr
		}
	}
	return res.Tools, res.Instructions, nil
}

// PrepareToolsWithEnv resolves each enabled MCP server against userEnv (with fallback to sysLookup),
// defers servers whose required user_env variables are unset (recording them in UnavailableMCP),
// isolates per-server connection failures into Failed (so one broken/unauthorized MCP server
// does not block healthy servers or unrelated turns), and connects or reuses cached connections
// keyed by resolved env fingerprint.
func (m *Manager) PrepareToolsWithEnv(
	ctx context.Context,
	servers []*config.MCPServerConfig,
	iso *sandbox.UserIsolation,
	user, sessionID, workDir string,
	userEnv map[string]string,
	sysLookup func(string) (string, bool),
) (*PrepareResult, error) {
	type resolvedServer struct {
		cfg         *config.MCPServerConfig
		fingerprint string
	}
	var (
		ready       []resolvedServer
		unavailable map[string][]config.UserEnvSpec
	)
	for _, cfg := range servers {
		if cfg == nil || !cfg.Enabled {
			continue
		}
		resolved := cfg
		if len(cfg.UserEnv) > 0 {
			var missingReq []config.UserEnvSpec
			resolved, missingReq = cfg.ResolveForUser(userEnv, sysLookup)
			if len(missingReq) > 0 {
				// Evict any stale or in-flight connection for this server/user (e.g. after /unset).
				m.closeServerForUser(cfg.Name, user)
				if unavailable == nil {
					unavailable = make(map[string][]config.UserEnvSpec)
				}
				unavailable[cfg.Name] = missingReq
				continue
			}
		}
		ready = append(ready, resolvedServer{
			cfg:         resolved,
			fingerprint: resolved.EnvFingerprint(),
		})
	}
	if len(ready) == 0 {
		return &PrepareResult{UnavailableMCP: unavailable}, nil
	}

	type connResult struct {
		cfg    *config.MCPServerConfig
		client *Client
		key    string
		err    error
	}
	results := make([]connResult, len(ready))
	if len(ready) == 1 {
		rs := ready[0]
		c, err := m.getOrConnect(ctx, rs.cfg, rs.fingerprint, iso, user, sessionID, workDir)
		results[0] = connResult{cfg: rs.cfg, client: c, key: cacheKey(rs.cfg, user, sessionID, workDir), err: err}
	} else {
		var wg sync.WaitGroup
		sem := make(chan struct{}, 6)
		for i, rs := range ready {
			wg.Add(1)
			go func(idx int, item resolvedServer) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				c, err := m.getOrConnect(ctx, item.cfg, item.fingerprint, iso, user, sessionID, workDir)
				results[idx] = connResult{cfg: item.cfg, client: c, key: cacheKey(item.cfg, user, sessionID, workDir), err: err}
			}(i, rs)
		}
		wg.Wait()
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var failed map[string]error
	healthy := make([]connResult, 0, len(results))
	for _, r := range results {
		if r.err != nil {
			if failed == nil {
				failed = make(map[string]error)
			}
			failed[r.cfg.Name] = r.err
			continue
		}
		if r.client != nil {
			healthy = append(healthy, r)
		}
	}

	// Count candidate exposed names to detect and disambiguate any sanitization collisions.
	nameCounts := make(map[string]int)
	for _, r := range healthy {
		for _, spec := range r.client.Tools() {
			nameCounts[ExposedToolName(r.cfg.Name, spec.Name)]++
		}
	}

	var (
		out          []tools.Tool
		instructions map[string]string
	)
	for _, r := range healthy {
		key := r.key
		client := r.client
		onExpired := func() {
			m.Invalidate(key, client)
		}
		for _, spec := range client.Tools() {
			exposed := ExposedToolName(r.cfg.Name, spec.Name)
			if nameCounts[exposed] > 1 {
				exposed = disambiguatedExposedToolName(r.cfg.Name, spec.Name)
			}
			out = append(out, newRemoteTool(client, spec, exposed, onExpired))
		}
		if ins := client.InitResult().Instructions; ins != "" {
			if instructions == nil {
				instructions = make(map[string]string)
			}
			instructions[r.cfg.Name] = ins
		}
	}
	return &PrepareResult{
		Tools:          out,
		Instructions:   instructions,
		UnavailableMCP: unavailable,
		Failed:         failed,
	}, nil
}

// Invalidate removes and closes a cached client entry if it still matches target.
// When target is nil, any matching in-flight connection for key is also invalidated.
func (m *Manager) Invalidate(key string, target *Client) {
	if m == nil {
		return
	}
	m.mu.Lock()
	var toClose *Client
	if existing, ok := m.clients[key]; ok && (target == nil || existing.client == target) {
		toClose = existing.client
		delete(m.clients, key)
	}
	if target == nil {
		if flight, ok := m.inFlight[key]; ok {
			flight.invalidated.Store(true)
			delete(m.inFlight, key)
		}
	}
	m.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

// Snapshot returns live connection status keyed by server name for the given (user, sessionID).
func (m *Manager) Snapshot(user, sessionID string) map[string]ServerStatus {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	keys := make([]string, 0, len(m.clients))
	for k := range m.clients {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	out := make(map[string]ServerStatus, len(m.clients))
	for _, k := range keys {
		entry := m.clients[k]
		if entry.user != user {
			continue
		}
		if entry.scope == config.MCPScopeSession && entry.sessionID != sessionID {
			continue
		}
		alive := entry.client.Alive()
		if prev, exists := out[entry.serverName]; exists && prev.Connected && !alive {
			continue
		}
		out[entry.serverName] = ServerStatus{
			Name:         entry.serverName,
			Connected:    alive,
			ToolCount:    len(entry.client.Tools()),
			ServerInfo:   entry.client.InitResult().ServerInfo,
			Instructions: entry.client.InitResult().Instructions,
		}
	}
	return out
}

func (m *Manager) getOrConnect(
	ctx context.Context,
	cfg *config.MCPServerConfig,
	envFP string,
	iso *sandbox.UserIsolation,
	user, sessionID, workDir string,
) (*Client, error) {
	scope := cfg.EffectiveScope()
	key := cacheKey(cfg, user, sessionID, workDir)

	for {
		m.mu.Lock()
		if m.clients == nil {
			m.clients = make(map[string]*managedClient)
		}
		if m.inFlight == nil {
			m.inFlight = make(map[string]*connectFlight)
		}
		if existing, ok := m.clients[key]; ok {
			if existing.client.Alive() && existing.envFingerprint == envFP {
				m.mu.Unlock()
				return existing.client, nil
			}
			// Evict dead/disconnected transport or stale credentials so the next turn reconnects cleanly.
			dead := existing.client
			delete(m.clients, key)
			m.mu.Unlock()
			_ = dead.Close()
			continue
		}
		if flight, busy := m.inFlight[key]; busy {
			m.mu.Unlock()
			select {
			case <-flight.done:
				if flight.invalidated.Load() || flight.envFingerprint != envFP {
					continue
				}
				if flight.err != nil {
					return nil, flight.err
				}
				if flight.client != nil && flight.client.Alive() {
					return flight.client, nil
				}
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		gen := m.generation
		flight := &connectFlight{
			done:           make(chan struct{}),
			serverName:     cfg.Name,
			scope:          scope,
			user:           user,
			sessionID:      sessionID,
			envFingerprint: envFP,
		}
		m.inFlight[key] = flight
		m.mu.Unlock()

		client, err := Connect(ctx, cfg, ConnectOptions{
			HTTPClient: m.HTTPClient,
			Isolation:  iso,
			WorkDir:    workDir,
			ClientName: "weft",
			ClientVer:  m.ClientVer,
		})

		var staleToClose *Client
		m.mu.Lock()
		if m.inFlight[key] == flight {
			delete(m.inFlight, key)
		}
		invalidated := m.generation != gen || flight.invalidated.Load()
		if err == nil {
			if invalidated {
				// Manager was closed or user/session invalidated while Connect was in flight.
				staleToClose = client
				client = nil
				err = fmt.Errorf("mcp server %q: connection invalidated during refresh or shutdown", cfg.Name)
			} else if existing, ok := m.clients[key]; ok && existing.client.Alive() && existing.envFingerprint == envFP {
				staleToClose = client
				client = existing.client
			} else {
				if existing, ok := m.clients[key]; ok {
					staleToClose = existing.client
				}
				m.clients[key] = &managedClient{
					serverName:     cfg.Name,
					client:         client,
					scope:          scope,
					user:           user,
					sessionID:      sessionID,
					envFingerprint: envFP,
				}
			}
		} else if invalidated {
			flight.invalidated.Store(true)
		}
		flight.client = client
		flight.err = err
		close(flight.done)
		m.mu.Unlock()

		if staleToClose != nil {
			_ = staleToClose.Close()
		}
		return client, err
	}
}

func (m *Manager) closeServerForUser(serverName, user string) {
	if m == nil || serverName == "" {
		return
	}
	m.mu.Lock()
	var toClose []*Client
	for key, entry := range m.clients {
		if entry.serverName == serverName && entry.user == user {
			toClose = append(toClose, entry.client)
			delete(m.clients, key)
		}
	}
	for key, flight := range m.inFlight {
		if flight.serverName == serverName && flight.user == user {
			flight.invalidated.Store(true)
			delete(m.inFlight, key)
		}
	}
	m.mu.Unlock()
	_ = closeClientsConcurrently(toClose)
}

// CloseUser terminates all cached and in-flight MCP connections (both user- and session-scoped)
// belonging to user so updated or revoked per-user credentials take effect immediately.
func (m *Manager) CloseUser(user string) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	var toClose []*Client
	for key, entry := range m.clients {
		if entry.user == user {
			toClose = append(toClose, entry.client)
			delete(m.clients, key)
		}
	}
	for key, flight := range m.inFlight {
		if flight.user == user {
			flight.invalidated.Store(true)
			delete(m.inFlight, key)
		}
	}
	m.mu.Unlock()
	return closeClientsConcurrently(toClose)
}

// CloseSession terminates all cached and in-flight session-scoped MCP connections belonging to
// (user, sessionID), leaving user-scoped connections and other sessions intact.
func (m *Manager) CloseSession(user, sessionID string) error {
	if m == nil {
		return nil
	}

	m.mu.Lock()
	var toClose []*Client
	for key, entry := range m.clients {
		if entry.scope == config.MCPScopeSession && entry.user == user && entry.sessionID == sessionID {
			toClose = append(toClose, entry.client)
			delete(m.clients, key)
		}
	}
	for key, flight := range m.inFlight {
		if flight.scope == config.MCPScopeSession && flight.user == user && flight.sessionID == sessionID {
			flight.invalidated.Store(true)
			delete(m.inFlight, key)
		}
	}
	m.mu.Unlock()

	return closeClientsConcurrently(toClose)
}

// Close terminates all active MCP client transports, invalidates all in-flight connects,
// and clears the cache.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.generation++
	toClose := make([]*Client, 0, len(m.clients))
	for _, entry := range m.clients {
		toClose = append(toClose, entry.client)
	}
	m.clients = make(map[string]*managedClient)
	for key, flight := range m.inFlight {
		flight.invalidated.Store(true)
		delete(m.inFlight, key)
	}
	m.mu.Unlock()

	return closeClientsConcurrently(toClose)
}

func closeClientsConcurrently(clients []*Client) error {
	if len(clients) == 0 {
		return nil
	}
	if len(clients) == 1 {
		return clients[0].Close()
	}
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	for _, c := range clients {
		wg.Add(1)
		go func(cl *Client) {
			defer wg.Done()
			if err := cl.Close(); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
		}(c)
	}
	wg.Wait()
	return firstErr
}

// ConnectOne opens a standalone one-shot connection (e.g. for `weft mcp tools <name>`).
func ConnectOne(ctx context.Context, cfg *config.MCPServerConfig, opts ConnectOptions) (*Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("mcp server config is required")
	}
	if len(cfg.UserEnv) > 0 {
		resolved, missingReq := cfg.ResolveForUser(opts.UserEnv, opts.SystemEnvLookup)
		if len(missingReq) > 0 {
			return nil, formatMissingUserEnvError(cfg.Name, missingReq)
		}
		cfg = resolved
		opts.UserEnv = nil
		opts.SystemEnvLookup = nil
	}
	return Connect(ctx, cfg, opts)
}
