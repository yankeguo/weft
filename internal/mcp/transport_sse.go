package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
)

// sseTransport implements the legacy MCP HTTP+SSE transport (2024-11-05):
// GET <url> opens an SSE event stream whose initial `endpoint` event provides
// the POST target URL, while JSON-RPC responses stream back via `message` events.
type sseTransport struct {
	baseURL    *url.URL
	headers    map[string]string
	httpClient *http.Client
	postURL    string

	streamCancel context.CancelFunc
	doneCh       chan struct{}
	closeOnce    sync.Once

	nextID atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan rpcResponsePayload
	closedErr error
}

func newSSETransport(ctx context.Context, cfg *config.MCPServerConfig, httpClient *http.Client) (*sseTransport, error) {
	parsedURL, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("mcp server %q: invalid SSE url %q", cfg.Name, cfg.URL)
	}
	if httpClient == nil {
		httpClient = llm.NewHTTPClient()
	}

	streamCtx, cancel := context.WithCancel(context.Background())

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("mcp server %q: build SSE request: %w", cfg.Name, err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	for k, v := range cfg.Headers {
		req.Header.Set(k, v)
	}

	// Enforce caller ctx cancellation during initial HTTP connect handshake.
	connectDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-connectDone:
		}
	}()

	resp, err := httpClient.Do(req)
	close(connectDone)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("mcp server %q: connect SSE %s: %w", cfg.Name, parsedURL.String(), err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		_ = resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("mcp server %q: SSE HTTP %d: %s", cfg.Name, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	t := &sseTransport{
		baseURL:      parsedURL,
		headers:      cfg.Headers,
		httpClient:   httpClient,
		streamCancel: cancel,
		doneCh:       make(chan struct{}),
		pending:      make(map[string]chan rpcResponsePayload),
	}

	endpointCh := make(chan string, 1)
	endpointErrCh := make(chan error, 1)
	go t.readSSELoop(streamCtx, resp.Body, endpointCh, endpointErrCh)

	select {
	case ep := <-endpointCh:
		t.postURL = ep
		return t, nil
	case err := <-endpointErrCh:
		_ = t.Close()
		return nil, fmt.Errorf("mcp server %q: waiting for SSE endpoint event: %w", cfg.Name, err)
	case <-ctx.Done():
		_ = t.Close()
		return nil, fmt.Errorf("mcp server %q: timed out waiting for SSE endpoint event: %w", cfg.Name, ctx.Err())
	}
}

func (t *sseTransport) readSSELoop(ctx context.Context, body io.ReadCloser, endpointCh chan<- string, endpointErrCh chan<- error) {
	defer close(t.doneCh)
	defer body.Close()

	var endpointSent bool
	err := llm.ReadSSE(ctx, body, func(ev llm.SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		switch ev.Event {
		case "endpoint":
			if !endpointSent {
				resolved, err := resolveSSEEndpoint(t.baseURL, data)
				if err != nil {
					return err
				}
				endpointSent = true
				endpointCh <- resolved
			}
		case "", "message":
			t.handleIncomingJSON([]byte(data))
		}
		return nil
	})

	if err == nil {
		err = errors.New("SSE stream closed")
	}
	if !endpointSent {
		select {
		case endpointErrCh <- err:
		default:
		}
	}

	t.pendingMu.Lock()
	t.closedErr = err
	for k, ch := range t.pending {
		ch <- rpcResponsePayload{err: err}
		delete(t.pending, k)
	}
	t.pendingMu.Unlock()
}

func resolveSSEEndpoint(base *url.URL, rawEndpoint string) (string, error) {
	ep := strings.TrimSpace(rawEndpoint)
	// Some servers wrap the endpoint string in JSON quotes or JSON {"uri": "..."}.
	if strings.HasPrefix(ep, "\"") {
		var unquoted string
		if err := json.Unmarshal([]byte(ep), &unquoted); err == nil {
			ep = strings.TrimSpace(unquoted)
		}
	} else if strings.HasPrefix(ep, "{") {
		var obj struct {
			URI      string `json:"uri"`
			Endpoint string `json:"endpoint"`
			URL      string `json:"url"`
		}
		if err := json.Unmarshal([]byte(ep), &obj); err == nil {
			for _, cand := range []string{obj.URI, obj.Endpoint, obj.URL} {
				if strings.TrimSpace(cand) != "" {
					ep = strings.TrimSpace(cand)
					break
				}
			}
		}
	}
	ref, err := url.Parse(ep)
	if err != nil {
		return "", fmt.Errorf("invalid SSE endpoint %q: %w", rawEndpoint, err)
	}
	return base.ResolveReference(ref).String(), nil
}

func (t *sseTransport) handleIncomingJSON(data []byte) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return
	}
	var msg rpcIncoming
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		return
	}
	if msg.Method == "ping" && len(msg.ID) > 0 && string(bytes.TrimSpace(msg.ID)) != "null" {
		go func(id json.RawMessage) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
			_, _, _ = t.postRaw(ctx, resp)
		}(msg.ID)
		return
	}
	key, hasID := normalizeIDKey(msg.ID)
	if !hasID || msg.Method != "" {
		return
	}

	t.pendingMu.Lock()
	ch, ok := t.pending[key]
	if ok {
		delete(t.pending, key)
	}
	t.pendingMu.Unlock()
	if !ok {
		return
	}
	if msg.Error != nil {
		ch <- rpcResponsePayload{err: msg.Error}
		return
	}
	ch <- rpcResponsePayload{result: msg.Result}
}

func (t *sseTransport) postRaw(ctx context.Context, payload []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.postURL, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, body, fmt.Errorf("POST %s: HTTP %d: %s", t.postURL, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return resp.StatusCode, body, nil
}

func (t *sseTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	key := intIDKey(id)
	ch := make(chan rpcResponsePayload, 1)

	t.pendingMu.Lock()
	if t.closedErr != nil {
		err := t.closedErr
		t.pendingMu.Unlock()
		return nil, err
	}
	t.pending[key] = ch
	t.pendingMu.Unlock()

	reqBytes, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		t.removePending(key)
		return nil, err
	}

	_, body, err := t.postRaw(ctx, reqBytes)
	if err != nil {
		t.removePending(key)
		return nil, err
	}

	// Some SSE servers return the JSON-RPC response inline on the POST response.
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '{' {
		var msg rpcIncoming
		if err := json.Unmarshal(trimmed, &msg); err == nil {
			if respKey, ok := normalizeIDKey(msg.ID); ok && respKey == key {
				t.removePending(key)
				if msg.Error != nil {
					return nil, msg.Error
				}
				return msg.Result, nil
			}
		}
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-ctx.Done():
		t.removePending(key)
		return nil, ctx.Err()
	}
}

func (t *sseTransport) Notify(ctx context.Context, method string, params any) error {
	payload, err := json.Marshal(rpcNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	_, _, err = t.postRaw(ctx, payload)
	return err
}

func (t *sseTransport) removePending(key string) {
	t.pendingMu.Lock()
	delete(t.pending, key)
	t.pendingMu.Unlock()
}

func (t *sseTransport) Close() error {
	t.closeOnce.Do(func() {
		if t.streamCancel != nil {
			t.streamCancel()
		}
		select {
		case <-t.doneCh:
		case <-time.After(2 * time.Second):
		}
	})
	return nil
}
