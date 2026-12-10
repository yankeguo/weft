package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
)

const maxHTTPResponseBytes = 32 * 1024 * 1024

func redactTransportURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "<invalid-url>"
	}
	if u.RawQuery != "" {
		u.RawQuery = "REDACTED"
	}
	u.Fragment = ""
	return u.Redacted()
}

func sanitizeHTTPError(err error) error {
	if err == nil {
		return nil
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		cp := *uerr
		cp.URL = redactTransportURL(uerr.URL)
		return &cp
	}
	return err
}

func validateTransportHeaders(serverName string, headers map[string]string) error {
	if len(headers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if strings.TrimSpace(k) == "" || strings.ContainsAny(k, "\r\n\x00") {
			return fmt.Errorf("mcp server %q: invalid HTTP header name", serverName)
		}
		if strings.ContainsAny(headers[k], "\r\n\x00") {
			return fmt.Errorf("mcp server %q: header %q contains invalid newline or NUL character", serverName, k)
		}
	}
	return nil
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		return "443"
	case "http", "ws":
		return "80"
	default:
		return ""
	}
}

func wrapMCPHTTPClient(base *http.Client, headers map[string]string, disableTimeout bool) *http.Client {
	if base == nil {
		base = llm.NewHTTPClient()
	}
	cp := *base
	if disableTimeout {
		cp.Timeout = 0
	}
	prevCheck := base.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if prevCheck != nil {
			if err := prevCheck(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 && !sameOriginURL(via[0].URL, req.URL) {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			req.Header.Del("Mcp-Session-Id")
			for k := range headers {
				req.Header.Del(k)
			}
		}
		return nil
	}
	return &cp
}

// streamableHTTPTransport implements the modern MCP Streamable HTTP transport (2025-03-26+):
// POST JSON-RPC messages to a single endpoint, handling both application/json and
// text/event-stream responses while propagating Mcp-Session-Id and MCP-Protocol-Version headers.
type streamableHTTPTransport struct {
	endpoint   string
	headers    map[string]string
	httpClient *http.Client

	nextID atomic.Int64
	closed atomic.Bool

	stateMu         sync.RWMutex
	sessionID       string
	protocolVersion string
	closeOnce       sync.Once
}

func newStreamableHTTPTransport(cfg *config.MCPServerConfig, httpClient *http.Client) (*streamableHTTPTransport, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("mcp server %q: invalid streamable-http url %q", cfg.Name, redactTransportURL(cfg.URL))
	}
	if err := validateTransportHeaders(cfg.Name, cfg.Headers); err != nil {
		return nil, err
	}
	return &streamableHTTPTransport{
		endpoint:   u.String(),
		headers:    cfg.Headers,
		httpClient: wrapMCPHTTPClient(httpClient, cfg.Headers, false),
	}, nil
}

func (t *streamableHTTPTransport) Alive() bool {
	return t != nil && !t.closed.Load()
}

func (t *streamableHTTPTransport) applyHeaders(req *http.Request) {
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	t.stateMu.RLock()
	sid := t.sessionID
	ver := t.protocolVersion
	t.stateMu.RUnlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	if ver != "" {
		req.Header.Set("MCP-Protocol-Version", ver)
	}
}

func (t *streamableHTTPTransport) captureResponseHeaders(resp *http.Response) {
	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
		t.stateMu.Lock()
		t.sessionID = sid
		t.stateMu.Unlock()
	}
}

func (t *streamableHTTPTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if t.closed.Load() {
		return nil, errors.New("streamable-http MCP transport closed")
	}
	id := t.nextID.Add(1)
	key := intIDKey(id)

	reqBytes, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(reqBytes))
	if err != nil {
		return nil, err
	}
	t.applyHeaders(req)
	hadSession := req.Header.Get("Mcp-Session-Id") != ""

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", redactTransportURL(t.endpoint), sanitizeHTTPError(err))
	}
	defer llm.DrainAndClose(resp.Body)

	t.captureResponseHeaders(resp)

	if resp.StatusCode == http.StatusNotFound && hadSession {
		// Per MCP Streamable HTTP spec, HTTP 404 for an existing Mcp-Session-Id means
		// the server expired/terminated the session and the client must re-initialize.
		t.stateMu.Lock()
		t.sessionID = ""
		t.stateMu.Unlock()
		t.closed.Store(true)
		return nil, fmt.Errorf("POST %s: HTTP 404 (%w)", redactTransportURL(t.endpoint), ErrSessionExpired)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("POST %s: HTTP %d: %s", redactTransportURL(t.endpoint), resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var result json.RawMessage
	if strings.EqualFold(mediaType, "text/event-stream") {
		result, err = readRPCFromSSE(ctx, resp.Body, key)
	} else if mediaType == "" || strings.EqualFold(mediaType, "application/json") || strings.HasSuffix(strings.ToLower(mediaType), "+json") {
		result, err = readRPCFromJSON(resp.Body, key)
	} else {
		rawSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("POST %s: unexpected Content-Type %q: %s", redactTransportURL(t.endpoint), mediaType, strings.TrimSpace(string(rawSnippet)))
	}
	if err != nil {
		return nil, err
	}

	if method == "initialize" {
		var initRes InitializeResult
		if json.Unmarshal(result, &initRes) == nil && strings.TrimSpace(initRes.ProtocolVersion) != "" {
			t.stateMu.Lock()
			t.protocolVersion = strings.TrimSpace(initRes.ProtocolVersion)
			t.stateMu.Unlock()
		}
	}
	return result, nil
}

func (t *streamableHTTPTransport) Notify(ctx context.Context, method string, params any) error {
	if t.closed.Load() {
		return errors.New("streamable-http MCP transport closed")
	}
	payload, err := json.Marshal(rpcNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	t.applyHeaders(req)

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s (%s): %w", redactTransportURL(t.endpoint), method, sanitizeHTTPError(err))
	}
	defer llm.DrainAndClose(resp.Body)
	t.captureResponseHeaders(resp)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("POST %s (%s): HTTP %d: %s", redactTransportURL(t.endpoint), method, resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}
	return nil
}

func (t *streamableHTTPTransport) Close() error {
	t.closeOnce.Do(func() {
		t.closed.Store(true)
		t.stateMu.Lock()
		sid := t.sessionID
		ver := t.protocolVersion
		t.sessionID = ""
		t.stateMu.Unlock()
		if sid == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.endpoint, nil)
		if err != nil {
			return
		}
		for k, v := range t.headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("Mcp-Session-Id", sid)
		if ver != "" {
			req.Header.Set("MCP-Protocol-Version", ver)
		}
		if resp, err := t.httpClient.Do(req); err == nil {
			llm.DrainAndClose(resp.Body)
		}
	})
	return nil
}

var errStopSSE = errors.New("matched rpc response")

func readRPCFromSSE(ctx context.Context, r io.Reader, wantKey string) (json.RawMessage, error) {
	var (
		found  bool
		result json.RawMessage
		rpcErr error
	)
	err := llm.ReadSSE(ctx, r, func(ev llm.SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		res, rErr, ok, parseErr := extractRPCMatch([]byte(data), wantKey)
		if parseErr != nil || !ok {
			return nil
		}
		found = true
		result = res
		rpcErr = rErr
		return errStopSSE
	})
	if err != nil && !errors.Is(err, errStopSSE) {
		return nil, fmt.Errorf("read streamable-http SSE: %w", err)
	}
	if !found {
		return nil, errors.New("streamable-http SSE stream ended without matching JSON-RPC response")
	}
	return result, rpcErr
}

func readRPCFromJSON(r io.Reader, wantKey string) (json.RawMessage, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxHTTPResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxHTTPResponseBytes {
		return nil, fmt.Errorf("JSON-RPC response exceeded maximum size (%d bytes)", maxHTTPResponseBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty JSON-RPC response body")
	}
	res, rpcErr, ok, parseErr := extractRPCMatch(trimmed, wantKey)
	if parseErr != nil {
		return nil, fmt.Errorf("decode JSON-RPC response: %w", parseErr)
	}
	if !ok {
		return nil, errors.New("JSON-RPC response did not contain matching request id")
	}
	return res, rpcErr
}

func extractRPCMatch(data []byte, wantKey string) (json.RawMessage, error, bool, error) {
	if len(data) == 0 {
		return nil, nil, false, nil
	}
	if data[0] == '[' {
		var batch []rpcIncoming
		if err := json.Unmarshal(data, &batch); err != nil {
			return nil, nil, false, err
		}
		for _, msg := range batch {
			if key, ok := normalizeIDKey(msg.ID); ok && key == wantKey && msg.Method == "" {
				if msg.Error != nil {
					return nil, msg.Error, true, nil
				}
				return msg.Result, nil, true, nil
			}
		}
		return nil, nil, false, nil
	}
	var msg rpcIncoming
	if err := json.Unmarshal(data, &msg); err != nil {
		return nil, nil, false, err
	}
	if key, ok := normalizeIDKey(msg.ID); ok && key == wantKey && msg.Method == "" {
		if msg.Error != nil {
			return nil, msg.Error, true, nil
		}
		return msg.Result, nil, true, nil
	}
	return nil, nil, false, nil
}
