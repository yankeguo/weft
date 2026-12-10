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

// sseTransport implements the legacy MCP HTTP+SSE transport (2024-11-05):
// GET <url> opens an SSE event stream whose initial `endpoint` event provides
// the POST target URL, while JSON-RPC responses stream back via `message` events.
type sseTransport struct {
	baseURL    *url.URL
	headers    map[string]string
	httpClient *http.Client

	postMu     sync.RWMutex
	postURL    string
	sameOrigin bool

	streamCtx    context.Context
	streamCancel context.CancelFunc
	closed       atomic.Bool
	doneCh       chan struct{}
	closeOnce    sync.Once

	nextID   atomic.Int64
	replySem chan struct{}

	pendingMu sync.Mutex
	pending   map[string]chan rpcResponsePayload
	closedErr error
}

func newSSETransport(ctx context.Context, cfg *config.MCPServerConfig, httpClient *http.Client) (*sseTransport, error) {
	parsedURL, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("mcp server %q: invalid SSE url %q", cfg.Name, redactTransportURL(cfg.URL))
	}
	if err := validateTransportHeaders(cfg.Name, cfg.Headers); err != nil {
		return nil, err
	}
	// Ensure long-lived SSE stream requests are not prematurely aborted by a client-level Timeout,
	// while stripping sensitive/custom headers on cross-origin redirects for both stream and POSTs.
	streamClient := wrapMCPHTTPClient(httpClient, cfg.Headers, true)
	postClient := wrapMCPHTTPClient(httpClient, cfg.Headers, false)

	streamCtx, cancel := context.WithCancel(context.Background())

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("mcp server %q: build SSE request: %w", cfg.Name, sanitizeHTTPError(err))
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	for k, v := range cfg.Headers {
		req.Header.Set(k, v)
	}

	// Enforce caller ctx cancellation only during the initial HTTP connect handshake.
	stopConnectCancel := context.AfterFunc(ctx, cancel)
	resp, err := streamClient.Do(req)
	wasCanceled := !stopConnectCancel()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("mcp server %q: connect SSE %s: %w", cfg.Name, redactTransportURL(parsedURL.String()), sanitizeHTTPError(err))
	}
	if wasCanceled {
		_ = resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("mcp server %q: connect SSE canceled: %w", cfg.Name, ctx.Err())
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		llm.DrainAndClose(resp.Body)
		cancel()
		return nil, fmt.Errorf("mcp server %q: SSE HTTP %d: %s", cfg.Name, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if ct := strings.TrimSpace(resp.Header.Get("Content-Type")); ct != "" {
		if mediaType, _, merr := mime.ParseMediaType(ct); merr == nil && !strings.EqualFold(mediaType, "text/event-stream") {
			llm.DrainAndClose(resp.Body)
			cancel()
			return nil, fmt.Errorf("mcp server %q: expected text/event-stream response, got %q", cfg.Name, mediaType)
		}
	}

	t := &sseTransport{
		baseURL:      parsedURL,
		headers:      cfg.Headers,
		httpClient:   postClient,
		streamCtx:    streamCtx,
		streamCancel: cancel,
		doneCh:       make(chan struct{}),
		replySem:     make(chan struct{}, 8),
		pending:      make(map[string]chan rpcResponsePayload),
	}

	endpointCh := make(chan string, 1)
	endpointErrCh := make(chan error, 1)
	go t.readSSELoop(streamCtx, resp.Body, endpointCh, endpointErrCh)

	select {
	case <-endpointCh:
		return t, nil
	case err := <-endpointErrCh:
		_ = t.Close()
		return nil, fmt.Errorf("mcp server %q: waiting for SSE endpoint event: %w", cfg.Name, err)
	case <-ctx.Done():
		_ = t.Close()
		return nil, fmt.Errorf("mcp server %q: timed out waiting for SSE endpoint event: %w", cfg.Name, ctx.Err())
	}
}

func (t *sseTransport) Alive() bool {
	if t == nil || t.closed.Load() {
		return false
	}
	t.pendingMu.Lock()
	alive := t.closedErr == nil
	t.pendingMu.Unlock()
	return alive
}

func (t *sseTransport) setPostURL(resolved string) {
	sameOrigin := false
	if parsed, err := url.Parse(resolved); err == nil && t.baseURL != nil {
		sameOrigin = sameOriginURL(t.baseURL, parsed)
	}
	t.postMu.Lock()
	t.postURL = resolved
	t.sameOrigin = sameOrigin
	t.postMu.Unlock()
}

func (t *sseTransport) getPostTarget() (string, bool) {
	t.postMu.RLock()
	defer t.postMu.RUnlock()
	return t.postURL, t.sameOrigin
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
				// Publish postURL under lock BEFORE notifying caller so concurrent
				// server pings can never race on t.postURL.
				t.setPostURL(resolved)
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
	resolved := base.ResolveReference(ref)
	if (resolved.Scheme != "http" && resolved.Scheme != "https") || resolved.Host == "" {
		return "", fmt.Errorf("invalid SSE endpoint %q: must resolve to http(s) URL", rawEndpoint)
	}
	return resolved.String(), nil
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
	if msg.Method != "" && len(msg.ID) > 0 && string(bytes.TrimSpace(msg.ID)) != "null" {
		if postURL, _ := t.getPostTarget(); postURL == "" {
			return
		}
		var replyPayload []byte
		if msg.Method == "ping" {
			replyPayload, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
		} else {
			replyPayload, _ = json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"error": map[string]any{
					"code":    -32601,
					"message": fmt.Sprintf("method %q not supported by client", msg.Method),
				},
			})
		}
		if len(replyPayload) > 0 {
			select {
			case t.replySem <- struct{}{}:
				go func(payload []byte) {
					defer func() { <-t.replySem }()
					ctx, cancel := context.WithTimeout(t.streamCtx, 5*time.Second)
					defer cancel()
					_, _, _ = t.postRaw(ctx, payload)
				}(replyPayload)
			default:
			}
		}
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
	postURL, sameOrigin := t.getPostTarget()
	if postURL == "" {
		return 0, nil, errors.New("SSE POST endpoint not yet received")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, postURL, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	// Only forward custom/auth headers to same-origin endpoints to prevent credential leakage.
	if sameOrigin {
		for k, v := range t.headers {
			req.Header.Set(k, v)
		}
	}

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("POST %s: %w", redactTransportURL(postURL), sanitizeHTTPError(err))
	}
	defer llm.DrainAndClose(resp.Body)

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, body, fmt.Errorf("POST %s: HTTP %d: %s", redactTransportURL(postURL), resp.StatusCode, strings.TrimSpace(string(body)))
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
		select {
		case t.replySem <- struct{}{}:
			go func(reqID int64, reason string) {
				defer func() { <-t.replySem }()
				cctx, cancel := context.WithTimeout(t.streamCtx, 2*time.Second)
				defer cancel()
				_ = t.Notify(cctx, "notifications/cancelled", map[string]any{
					"requestId": reqID,
					"reason":    reason,
				})
			}(id, ctx.Err().Error())
		default:
		}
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
		t.closed.Store(true)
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
