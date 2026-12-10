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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
)

// streamableHTTPTransport implements the modern MCP Streamable HTTP transport (2025-03-26+):
// POST JSON-RPC messages to a single endpoint, handling both application/json and
// text/event-stream responses while propagating Mcp-Session-Id and MCP-Protocol-Version headers.
type streamableHTTPTransport struct {
	endpoint   string
	headers    map[string]string
	httpClient *http.Client

	nextID atomic.Int64

	stateMu         sync.RWMutex
	sessionID       string
	protocolVersion string
	closeOnce       sync.Once
}

func newStreamableHTTPTransport(cfg *config.MCPServerConfig, httpClient *http.Client) (*streamableHTTPTransport, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("mcp server %q: invalid streamable-http url %q", cfg.Name, cfg.URL)
	}
	if httpClient == nil {
		httpClient = llm.NewHTTPClient()
	}
	return &streamableHTTPTransport{
		endpoint:   u.String(),
		headers:    cfg.Headers,
		httpClient: httpClient,
	}, nil
}

func (t *streamableHTTPTransport) applyHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range t.headers {
		req.Header.Set(k, v)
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

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", t.endpoint, err)
	}
	defer resp.Body.Close()

	t.captureResponseHeaders(resp)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("POST %s: HTTP %d: %s", t.endpoint, resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var result json.RawMessage
	if strings.EqualFold(mediaType, "text/event-stream") {
		result, err = readRPCFromSSE(ctx, resp.Body, key)
	} else {
		result, err = readRPCFromJSON(resp.Body, key)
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
		return fmt.Errorf("POST %s (%s): %w", t.endpoint, method, err)
	}
	defer resp.Body.Close()
	t.captureResponseHeaders(resp)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("POST %s (%s): HTTP %d: %s", t.endpoint, method, resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return nil
}

func (t *streamableHTTPTransport) Close() error {
	t.closeOnce.Do(func() {
		t.stateMu.RLock()
		sid := t.sessionID
		ver := t.protocolVersion
		t.stateMu.RUnlock()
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
			_ = resp.Body.Close()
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
	raw, err := io.ReadAll(io.LimitReader(r, 8*1024*1024))
	if err != nil {
		return nil, err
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
