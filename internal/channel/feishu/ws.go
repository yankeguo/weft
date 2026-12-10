package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/yankeguo/weft/internal/config"
)

const (
	wsMaxFrameBytes         = 16 << 20 // 16 MiB max single WebSocket frame
	wsMaxChunkParts         = 64       // max fragments in a multi-part pbbp2 message
	wsMaxChunkTotalBytes    = 8 << 20  // 8 MiB max reassembled multi-part payload
	wsMaxPendingChunkMsgs   = 256      // max concurrent incomplete chunk buffers
	wsChunkTTL              = 30 * time.Second
	wsMaxConcurrentHandlers = 64
	wsDefaultPingSec        = 120
	wsDefaultInitialBackoff = 2 * time.Second
	wsDefaultMaxBackoff     = 60 * time.Second
	wsDefaultHealthyUptime  = 10 * time.Second
	wsDialTimeout           = 30 * time.Second
	wsWriteTimeout          = 5 * time.Second
	wsMaxErrSnippetBytes    = 512
	wsMaxReconnectNonceSec  = 30
	wsMaxPongWait           = 30 * time.Second
	wsMinPongWait           = 50 * time.Millisecond
)

type wsClientConfig struct {
	ReconnectCount    int `json:"ReconnectCount"`
	ReconnectInterval int `json:"ReconnectInterval"` // seconds
	ReconnectNonce    int `json:"ReconnectNonce"`    // seconds
	PingInterval      int `json:"PingInterval"`      // seconds
}

type wsEndpointResp struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		URL          string         `json:"URL"`
		ClientConfig wsClientConfig `json:"ClientConfig"`
	} `json:"data"`
}

// wsAckPayload is the JSON body Feishu expects inside data-frame ACK payloads.
type wsAckPayload struct {
	Code int               `json:"code"`
	Data []byte            `json:"data,omitempty"` // json.Marshal base64-encodes []byte as Feishu requires
	Head map[string]string `json:"headers,omitempty"`
}

type frameChunkBuf struct {
	total      int
	parts      [][]byte
	got        []bool
	received   int
	totalBytes int
	updatedAt  time.Time
}

// wsClient manages Feishu/Lark WebSocket long-connection lifecycle with ping/pong
// keepalive + pong timeout, dynamic PingInterval updates, bounded multi-part frame
// reassembly, immediate ACK, WaitGroup-tracked handlers, and jittered reconnect backoff.
type wsClient struct {
	channelName string
	baseURL     string
	appID       string
	appSecret   string
	httpClient  *http.Client
	onData      func(ctx context.Context, msgType string, payload []byte) ([]byte, error)

	// Tunable lifecycle durations (defaults set in newWSClient; overridable in tests).
	initialBackoff      time.Duration
	maxBackoff          time.Duration
	healthyThreshold    time.Duration
	pingOverride        time.Duration
	pongTimeoutOverride time.Duration

	mu                   sync.Mutex
	conn                 *websocket.Conn
	runCancel            context.CancelFunc
	closed               bool
	chunks               map[string]*frameChunkBuf
	pingSec              int
	reconnectIntervalSec int
	reconnectNonceSec    int
	serviceID            int32

	logMu   sync.Mutex
	logf    func(format string, args ...any)
	writeMu sync.Mutex
}

func newWSClient(channelName, baseURL, appID, appSecret string, httpClient *http.Client, onData func(ctx context.Context, msgType string, payload []byte) ([]byte, error)) *wsClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if strings.TrimSpace(channelName) == "" {
		channelName = "feishu"
	}
	return &wsClient{
		channelName:      channelName,
		baseURL:          strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		appID:            appID,
		appSecret:        appSecret,
		httpClient:       httpClient,
		onData:           onData,
		initialBackoff:   wsDefaultInitialBackoff,
		maxBackoff:       wsDefaultMaxBackoff,
		healthyThreshold: wsDefaultHealthyUptime,
		chunks:           make(map[string]*frameChunkBuf),
		pingSec:          wsDefaultPingSec,
	}
}

func (c *wsClient) setLogger(logf func(format string, args ...any)) {
	c.logMu.Lock()
	c.logf = logf
	c.logMu.Unlock()
}

func (c *wsClient) log(format string, args ...any) {
	c.logMu.Lock()
	fn := c.logf
	c.logMu.Unlock()
	if fn != nil {
		fn(format, args...)
	}
}

func (c *wsClient) recoverPanic(where string) {
	if r := recover(); r != nil {
		c.log("[channel:%s] recovered panic in %s: %v", c.channelName, where, r)
	}
}

func (c *wsClient) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	runCtx, runCancel := context.WithCancel(ctx)
	c.runCancel = runCancel
	c.mu.Unlock()

	defer func() {
		runCancel()
		c.mu.Lock()
		c.runCancel = nil
		c.mu.Unlock()
	}()

	backoff := c.initialBackoff
	if backoff <= 0 {
		backoff = wsDefaultInitialBackoff
	}
	maxBackoff := c.maxBackoff
	if maxBackoff <= 0 {
		maxBackoff = wsDefaultMaxBackoff
	}

	for {
		if runCtx.Err() != nil {
			if c.isClosed() {
				return nil
			}
			return ctx.Err()
		}

		uptime, err := c.connectAndServe(runCtx)
		if runCtx.Err() != nil {
			if c.isClosed() {
				return nil
			}
			return ctx.Err()
		}

		base := c.effectiveBaseBackoff(backoff, maxBackoff)
		if uptime >= c.healthyThreshold {
			backoff = base
		} else if backoff < base {
			backoff = base
		}

		wait := c.jitteredWait(backoff, maxBackoff)
		if err != nil {
			c.log("[channel:%s] ws disconnected after %s (%v); reconnecting in %s",
				c.channelName, uptime.Round(time.Millisecond), sanitizeWSError(err), wait.Round(time.Millisecond))
		} else {
			c.log("[channel:%s] ws closed after %s; reconnecting in %s",
				c.channelName, uptime.Round(time.Millisecond), wait.Round(time.Millisecond))
		}

		timer := time.NewTimer(wait)
		select {
		case <-runCtx.Done():
			timer.Stop()
			if c.isClosed() {
				return nil
			}
			return ctx.Err()
		case <-timer.C:
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (c *wsClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *wsClient) effectiveBaseBackoff(cur, maxBackoff time.Duration) time.Duration {
	base := c.initialBackoff
	if base <= 0 {
		base = wsDefaultInitialBackoff
	}
	c.mu.Lock()
	ri := c.reconnectIntervalSec
	c.mu.Unlock()
	// Honor server-supplied ReconnectInterval in normal production mode (when not
	// overridden to sub-second test backoff).
	if ri > 0 && base >= time.Second {
		srvDur := time.Duration(ri) * time.Second
		if srvDur < time.Second {
			srvDur = time.Second
		}
		if srvDur > maxBackoff {
			srvDur = maxBackoff
		}
		base = srvDur
	}
	if base > maxBackoff {
		return maxBackoff
	}
	return base
}

func (c *wsClient) jitteredWait(backoff, maxBackoff time.Duration) time.Duration {
	if backoff <= 0 {
		return time.Millisecond
	}
	c.mu.Lock()
	nonceSec := c.reconnectNonceSec
	c.mu.Unlock()

	wait := backoff
	if nonceSec > 0 && backoff >= time.Second {
		if nonceSec > wsMaxReconnectNonceSec {
			nonceSec = wsMaxReconnectNonceSec
		}
		maxJitter := time.Duration(nonceSec) * time.Second
		if maxJitter > backoff {
			maxJitter = backoff
		}
		if maxJitter > 0 {
			wait += time.Duration(rand.Int64N(int64(maxJitter)))
		}
	} else {
		// +/-20% jitter to avoid reconnect thundering herds.
		span := backoff / 5
		if span > 0 {
			wait = backoff - span + time.Duration(rand.Int64N(int64(2*span)))
		}
	}
	if wait > maxBackoff {
		wait = maxBackoff
	}
	if wait <= 0 {
		wait = time.Millisecond
	}
	return wait
}

func (c *wsClient) Close() error {
	c.mu.Lock()
	c.closed = true
	conn := c.conn
	c.conn = nil
	cancel := c.runCancel
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if conn != nil {
		return conn.Close(websocket.StatusNormalClosure, "shutdown")
	}
	return nil
}

func (c *wsClient) fetchEndpoint(ctx context.Context) (string, wsClientConfig, error) {
	reqCtx := ctx
	var cancel context.CancelFunc
	if c.httpClient.Timeout == 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			reqCtx, cancel = context.WithTimeout(ctx, wsDialTimeout)
			defer cancel()
		}
	}

	body, _ := json.Marshal(map[string]string{
		"AppID":     c.appID,
		"AppSecret": c.appSecret,
	})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+"/callback/ws/endpoint", bytes.NewReader(body))
	if err != nil {
		return "", wsClientConfig{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("locale", "zh")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", wsClientConfig{}, fmt.Errorf("feishu ws endpoint: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", wsClientConfig{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", wsClientConfig{}, fmt.Errorf("feishu ws endpoint HTTP %d: %s", resp.StatusCode, truncateErrSnippet(raw))
	}
	var parsed wsEndpointResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", wsClientConfig{}, fmt.Errorf("parse ws endpoint response: %w", err)
	}
	if parsed.Code != 0 || parsed.Data.URL == "" {
		return "", wsClientConfig{}, fmt.Errorf("feishu ws endpoint error %d: %s", parsed.Code, parsed.Msg)
	}
	return parsed.Data.URL, parsed.Data.ClientConfig, nil
}

func (c *wsClient) effectivePingDurationLocked() time.Duration {
	if c.pingOverride > 0 {
		return c.pingOverride
	}
	sec := c.pingSec
	if sec <= 0 {
		sec = wsDefaultPingSec
	}
	return time.Duration(sec) * time.Second
}

func (c *wsClient) effectivePongTimeout(pingDur time.Duration) time.Duration {
	if c.pongTimeoutOverride > 0 {
		return c.pongTimeoutOverride
	}
	wait := pingDur / 2
	if wait > wsMaxPongWait {
		wait = wsMaxPongWait
	}
	if wait < wsMinPongWait {
		wait = wsMinPongWait
	}
	return wait
}

func (c *wsClient) connectAndServe(ctx context.Context) (time.Duration, error) {
	wsURL, cfg, err := c.fetchEndpoint(ctx)
	if err != nil {
		return 0, err
	}

	var svcID int32
	if u, perr := url.Parse(wsURL); perr == nil {
		if sid, serr := strconv.ParseInt(u.Query().Get("service_id"), 10, 32); serr == nil {
			svcID = int32(sid)
		}
	}

	dialCtx := ctx
	var dialCancel context.CancelFunc
	if c.httpClient.Timeout == 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			dialCtx, dialCancel = context.WithTimeout(ctx, wsDialTimeout)
			defer dialCancel()
		}
	}

	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return 0, fmt.Errorf("feishu ws dial %s: %w", config.RedactURL(wsURL), sanitizeWSError(err))
	}
	connectedAt := time.Now()
	conn.SetReadLimit(wsMaxFrameBytes)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "shutdown")
		return 0, context.Canceled
	}
	c.conn = conn
	c.serviceID = svcID
	if cfg.PingInterval > 0 {
		c.pingSec = cfg.PingInterval
	}
	if cfg.ReconnectInterval > 0 {
		c.reconnectIntervalSec = cfg.ReconnectInterval
	}
	if cfg.ReconnectNonce >= 0 {
		c.reconnectNonceSec = cfg.ReconnectNonce
	}
	pingDur := c.effectivePingDurationLocked()
	c.mu.Unlock()

	connCtx, cancelConn := context.WithCancel(ctx)
	var connWG sync.WaitGroup

	defer func() {
		cancelConn()
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		// Drop any incomplete multi-part buffers from the dead connection.
		c.chunks = make(map[string]*frameChunkBuf)
		c.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		connWG.Wait()
	}()

	pongCh := make(chan struct{}, 1)
	pingResetCh := make(chan time.Duration, 1)

	// Periodic ping + pong-timeout loop with dynamic PingInterval updates.
	connWG.Add(1)
	go func() {
		defer connWG.Done()
		defer c.recoverPanic("ws ping loop")

		curDur := pingDur
		ticker := time.NewTicker(curDur)
		defer ticker.Stop()

		var pongTimer *time.Timer
		var pongC <-chan time.Time
		stopPongTimer := func() {
			if pongTimer != nil {
				if !pongTimer.Stop() {
					select {
					case <-pongTimer.C:
					default:
					}
				}
				pongTimer = nil
			}
			pongC = nil
		}
		defer stopPongTimer()

		waitingPong := false
		for {
			select {
			case <-connCtx.Done():
				return
			case newDur := <-pingResetCh:
				if newDur > 0 && newDur != curDur {
					curDur = newDur
					ticker.Reset(curDur)
				}
			case <-pongCh:
				waitingPong = false
				stopPongTimer()
			case <-pongC:
				if waitingPong {
					c.log("[channel:%s] ws pong timeout (%s); reconnecting", c.channelName, c.effectivePongTimeout(curDur))
					cancelConn()
					return
				}
			case <-ticker.C:
				if waitingPong {
					c.log("[channel:%s] ws missed pong; reconnecting", c.channelName)
					cancelConn()
					return
				}
				c.mu.Lock()
				sid := c.serviceID
				c.mu.Unlock()
				ping := &Frame{
					Service: sid,
					Method:  FrameMethodControl,
					Headers: []Header{{Key: "type", Value: "ping"}},
				}
				if err := c.writeFrame(connCtx, conn, ping); err != nil {
					if connCtx.Err() == nil {
						c.log("[channel:%s] ws ping write failed: %v", c.channelName, err)
					}
					cancelConn()
					return
				}
				waitingPong = true
				stopPongTimer()
				pongTimer = time.NewTimer(c.effectivePongTimeout(curDur))
				pongC = pongTimer.C
			}
		}
	}()

	sem := make(chan struct{}, wsMaxConcurrentHandlers)
	for {
		_, data, err := conn.Read(connCtx)
		if err != nil {
			return time.Since(connectedAt), err
		}
		frame, err := UnmarshalFrame(data)
		if err != nil {
			c.log("[channel:%s] ws decode pbbp2 frame failed: %v", c.channelName, err)
			continue
		}
		switch frame.Method {
		case FrameMethodControl:
			if frame.GetHeader("type") == "pong" {
				select {
				case pongCh <- struct{}{}:
				default:
				}
				if len(frame.Payload) > 0 {
					var updated wsClientConfig
					if json.Unmarshal(frame.Payload, &updated) == nil {
						var newDur time.Duration
						c.mu.Lock()
						if updated.PingInterval > 0 {
							c.pingSec = updated.PingInterval
							if c.pingOverride == 0 {
								newDur = time.Duration(updated.PingInterval) * time.Second
							}
						}
						if updated.ReconnectInterval > 0 {
							c.reconnectIntervalSec = updated.ReconnectInterval
						}
						if updated.ReconnectNonce > 0 {
							c.reconnectNonceSec = updated.ReconnectNonce
						}
						c.mu.Unlock()
						if newDur > 0 {
							// Drain any older queued reset so the latest interval wins.
							select {
							case <-pingResetCh:
							default:
							}
							select {
							case pingResetCh <- newDur:
							default:
							}
						}
					}
				}
			}
		case FrameMethodData:
			select {
			case sem <- struct{}{}:
			case <-connCtx.Done():
				return time.Since(connectedAt), connCtx.Err()
			}
			connWG.Add(1)
			go func(fr *Frame) {
				defer connWG.Done()
				defer func() { <-sem }()
				defer c.recoverPanic("ws data frame")
				c.handleDataFrame(connCtx, conn, fr)
			}(frame)
		}
	}
}

func (c *wsClient) handleDataFrame(ctx context.Context, conn *websocket.Conn, frame *Frame) {
	msgType := frame.GetHeader("type")
	msgID := frame.GetHeader("message_id")
	payload := frame.Payload

	// Reassemble multi-part frames when sum > 1.
	if sumStr := frame.GetHeader("sum"); sumStr != "" {
		sum, err := strconv.Atoi(sumStr)
		if err != nil || sum < 1 {
			c.log("[channel:%s] ws invalid sum header %q; dropping frame", c.channelName, sumStr)
			return
		}
		if sum > 1 {
			seqStr := frame.GetHeader("seq")
			seq, serr := strconv.Atoi(seqStr)
			if serr != nil || msgID == "" {
				c.log("[channel:%s] ws invalid chunk headers (msg_id=%q sum=%d seq=%q); dropping frame",
					c.channelName, msgID, sum, seqStr)
				return
			}
			full, complete := c.combineChunk(msgID, sum, seq, payload)
			if !complete {
				return
			}
			payload = full
		}
	}

	started := time.Now()
	ack := wsAckPayload{Code: http.StatusOK}
	if c.onData != nil {
		respData, err := c.onData(ctx, msgType, payload)
		if err != nil {
			ack.Code = http.StatusInternalServerError
			c.log("[channel:%s] ws handler error (%s): %v", c.channelName, msgType, err)
		} else if len(respData) > 0 {
			ack.Data = respData
		}
	}

	ackBytes, _ := json.Marshal(ack)
	reply := &Frame{
		SeqID:           frame.SeqID,
		LogID:           frame.LogID,
		Service:         frame.Service,
		Method:          frame.Method,
		Headers:         append([]Header(nil), frame.Headers...),
		PayloadEncoding: frame.PayloadEncoding,
		PayloadType:     frame.PayloadType,
		Payload:         ackBytes,
		LogIDNew:        frame.LogIDNew,
	}
	reply.SetHeader("biz_rt", strconv.FormatInt(time.Since(started).Milliseconds(), 10))
	if err := c.writeFrame(ctx, conn, reply); err != nil && ctx.Err() == nil {
		c.log("[channel:%s] ws ack write failed: %v", c.channelName, err)
	}
}

func (c *wsClient) combineChunk(msgID string, sum, seq int, part []byte) ([]byte, bool) {
	if msgID == "" || sum <= 1 || sum > wsMaxChunkParts || seq < 0 || seq >= sum {
		if sum > wsMaxChunkParts {
			c.log("[channel:%s] ws rejected oversized chunk count sum=%d (max %d)", c.channelName, sum, wsMaxChunkParts)
		}
		return nil, false
	}
	if len(part) > wsMaxChunkTotalBytes {
		c.log("[channel:%s] ws rejected oversized chunk payload (%d bytes)", c.channelName, len(part))
		return nil, false
	}

	c.mu.Lock()
	now := time.Now()
	for k, v := range c.chunks {
		if now.Sub(v.updatedAt) > wsChunkTTL {
			delete(c.chunks, k)
		}
	}

	buf, ok := c.chunks[msgID]
	if !ok || buf.total != sum {
		if !ok && len(c.chunks) >= wsMaxPendingChunkMsgs {
			// Evict oldest incomplete buffer to stay strictly bounded.
			var oldestKey string
			var oldestTime time.Time
			for k, v := range c.chunks {
				if oldestKey == "" || v.updatedAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.updatedAt
				}
			}
			if oldestKey != "" {
				delete(c.chunks, oldestKey)
			}
		}
		buf = &frameChunkBuf{
			total: sum,
			parts: make([][]byte, sum),
			got:   make([]bool, sum),
		}
		c.chunks[msgID] = buf
	}

	if !buf.got[seq] {
		if buf.totalBytes+len(part) > wsMaxChunkTotalBytes {
			delete(c.chunks, msgID)
			c.mu.Unlock()
			c.log("[channel:%s] ws reassembled message %q exceeded %d bytes; dropped", c.channelName, msgID, wsMaxChunkTotalBytes)
			return nil, false
		}
		buf.parts[seq] = append([]byte(nil), part...)
		buf.got[seq] = true
		buf.received++
		buf.totalBytes += len(part)
	}
	buf.updatedAt = now
	if buf.received < sum {
		c.mu.Unlock()
		return nil, false
	}

	delete(c.chunks, msgID)
	parts := buf.parts
	totalBytes := buf.totalBytes
	c.mu.Unlock()

	var out bytes.Buffer
	out.Grow(totalBytes)
	for _, p := range parts {
		out.Write(p)
	}
	return out.Bytes(), true
}

func (c *wsClient) writeFrame(ctx context.Context, conn *websocket.Conn, f *Frame) error {
	raw := f.Marshal()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
	defer cancel()
	return conn.Write(wCtx, websocket.MessageBinary, raw)
}

func truncateErrSnippet(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) <= wsMaxErrSnippetBytes {
		return s
	}
	return s[:wsMaxErrSnippetBytes] + "...(truncated)"
}

// sanitizeWSError strips query parameters (such as Feishu WS ticket/access_key)
// from any embedded URLs inside WebSocket dial/connection error strings.
func sanitizeWSError(err error) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	if !strings.Contains(s, "://") || !strings.Contains(s, "?") {
		return err
	}
	// Replace any http(s)/ws(s) URL token containing '?' with its redacted form.
	fields := strings.Fields(s)
	changed := false
	for i, tok := range fields {
		trimmed := strings.Trim(tok, `"'():;,`)
		if (strings.HasPrefix(trimmed, "ws://") || strings.HasPrefix(trimmed, "wss://") ||
			strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://")) &&
			strings.Contains(trimmed, "?") {
			redacted := config.RedactURL(trimmed)
			fields[i] = strings.Replace(tok, trimmed, redacted, 1)
			changed = true
		}
	}
	if !changed {
		return err
	}
	return fmt.Errorf("%s", strings.Join(fields, " "))
}
