package dingtalk

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/yankeguo/weft/internal/config"
)

const (
	defaultDialTimeout     = 15 * time.Second
	defaultWriteTimeout    = 15 * time.Second
	defaultPingInterval    = 30 * time.Second
	defaultInitialBackoff  = 2 * time.Second
	defaultMaxBackoff      = 60 * time.Second
	defaultHealthyUptime   = 10 * time.Second
	maxCallbackConcurrency = 32
)

// streamFrame is the JSON envelope pushed by DingTalk's Stream Mode WebSocket gateway.
type streamFrame struct {
	SpecVersion string            `json:"specVersion"`
	Type        string            `json:"type"` // "SYSTEM" | "CALLBACK" | "EVENT"
	Headers     map[string]string `json:"headers"`
	Data        string            `json:"data"`
}

func (f streamFrame) messageID() string {
	if f.Headers == nil {
		return ""
	}
	return f.Headers["messageId"]
}

func (f streamFrame) topic() string {
	if f.Headers == nil {
		return ""
	}
	return f.Headers["topic"]
}

// streamResponse is the ACK envelope returned by the client over the Stream WebSocket.
type streamResponse struct {
	Code    int               `json:"code"`
	Headers map[string]string `json:"headers"`
	Message string            `json:"message"`
	Data    string            `json:"data"`
}

// wsClient manages the DingTalk Stream Mode WebSocket long connection:
// ticket registration (/v1.0/gateway/connections/open), SYSTEM ping/disconnect handling,
// fast ACK + bounded concurrent callback dispatch, and exponential reconnect backoff.
type wsClient struct {
	channelName string
	api         *apiClient
	httpClient  *http.Client

	onBotMessage   func(ctx context.Context, rawData string)
	onCardCallback func(ctx context.Context, rawData string) (respData string, statusCode int)

	dialTimeout    time.Duration
	pingInterval   time.Duration
	initialBackoff time.Duration
	maxBackoff     time.Duration
	healthyUptime  time.Duration

	mu        sync.Mutex
	active    *websocket.Conn
	writeMu   sync.Mutex
	cancelRun context.CancelFunc
	closed    bool
	logf      func(format string, args ...any)

	cbSem chan struct{}
	cbWG  sync.WaitGroup
}

func newWSClient(
	channelName string,
	api *apiClient,
	httpClient *http.Client,
	onBotMessage func(context.Context, string),
	onCardCallback func(context.Context, string) (string, int),
) *wsClient {
	return &wsClient{
		channelName:    channelName,
		api:            api,
		httpClient:     httpClient,
		onBotMessage:   onBotMessage,
		onCardCallback: onCardCallback,
		dialTimeout:    defaultDialTimeout,
		pingInterval:   defaultPingInterval,
		initialBackoff: defaultInitialBackoff,
		maxBackoff:     defaultMaxBackoff,
		healthyUptime:  defaultHealthyUptime,
		cbSem:          make(chan struct{}, maxCallbackConcurrency),
	}
}

func (c *wsClient) SetLogger(logf func(format string, args ...any)) {
	c.mu.Lock()
	c.logf = logf
	c.mu.Unlock()
}

func (c *wsClient) log(format string, args ...any) {
	c.mu.Lock()
	fn := c.logf
	c.mu.Unlock()
	if fn != nil {
		fn(format, args...)
	}
}

func (c *wsClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *wsClient) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	c.cancelRun = cancelRun
	c.mu.Unlock()

	defer func() {
		cancelRun()
		c.mu.Lock()
		c.cancelRun = nil
		c.mu.Unlock()
	}()

	backoff := c.initialBackoff
	if backoff <= 0 {
		backoff = defaultInitialBackoff
	}
	maxBackoff := c.maxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	healthyUptime := c.healthyUptime
	if healthyUptime <= 0 {
		healthyUptime = defaultHealthyUptime
	}

	for {
		if runCtx.Err() != nil {
			if ctx.Err() == nil && c.isClosed() {
				return nil
			}
			return runCtx.Err()
		}
		uptime, err := c.connectAndServe(runCtx)
		if runCtx.Err() != nil {
			if ctx.Err() == nil && c.isClosed() {
				return nil
			}
			return runCtx.Err()
		}
		if err == nil || uptime >= healthyUptime {
			backoff = c.initialBackoff
			if backoff <= 0 {
				backoff = defaultInitialBackoff
			}
		}
		wait := jitterDuration(backoff)
		if err != nil {
			c.log("[channel:%s] dingtalk stream disconnected (%v); reconnecting in %s", c.channelName, err, wait.Round(time.Millisecond))
		}
		timer := time.NewTimer(wait)
		select {
		case <-runCtx.Done():
			timer.Stop()
			if ctx.Err() == nil && c.isClosed() {
				return nil
			}
			return runCtx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (c *wsClient) Close() error {
	c.mu.Lock()
	c.closed = true
	cancelRun := c.cancelRun
	conn := c.active
	c.active = nil
	c.mu.Unlock()

	if cancelRun != nil {
		cancelRun()
	}
	var err error
	if conn != nil {
		err = conn.Close(websocket.StatusNormalClosure, "shutdown")
	}
	c.cbWG.Wait()
	return err
}

func (c *wsClient) connectAndServe(ctx context.Context) (time.Duration, error) {
	openTimeout := c.dialTimeout
	if openTimeout <= 0 {
		openTimeout = defaultDialTimeout
	}
	openCtx, openCancel := context.WithTimeout(ctx, openTimeout)
	info, err := c.api.OpenConnection(openCtx)
	openCancel()
	if err != nil {
		return 0, err
	}

	wsURL, err := appendTicketQuery(info.Endpoint, info.Ticket)
	if err != nil {
		return 0, fmt.Errorf("dingtalk build stream URL: %w", err)
	}

	dialOpts := &websocket.DialOptions{}
	if c.httpClient != nil {
		dialOpts.HTTPClient = c.httpClient
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, openTimeout)
	conn, _, err := websocket.Dial(dialCtx, wsURL, dialOpts)
	dialCancel()
	if err != nil {
		return 0, fmt.Errorf("dingtalk stream dial %s: %w", config.RedactURL(info.Endpoint), err)
	}
	conn.SetReadLimit(16 << 20)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "closed")
		return 0, context.Canceled
	}
	c.active = conn
	c.mu.Unlock()

	connCtx, cancelConn := context.WithCancel(ctx)
	var connWG sync.WaitGroup

	defer func() {
		cancelConn()
		c.mu.Lock()
		if c.active == conn {
			c.active = nil
		}
		c.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		connWG.Wait()
	}()

	connectedAt := time.Now()
	c.log("[channel:%s] dingtalk stream connected (%s)", c.channelName, config.RedactURL(info.Endpoint))

	// Periodic WebSocket protocol ping as defense-in-depth alongside DingTalk SYSTEM/ping frames.
	pingInterval := c.pingInterval
	if pingInterval <= 0 {
		pingInterval = defaultPingInterval
	}
	pingErrCh := make(chan error, 1)
	connWG.Add(1)
	go func() {
		defer connWG.Done()
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				pCtx, pCancel := context.WithTimeout(connCtx, 10*time.Second)
				err := conn.Ping(pCtx)
				pCancel()
				if err != nil && connCtx.Err() == nil {
					select {
					case pingErrCh <- fmt.Errorf("ws ping failed: %w", err):
					default:
					}
					return
				}
			}
		}
	}()

	readErrCh := make(chan error, 1)
	connWG.Add(1)
	go func() {
		defer connWG.Done()
		for {
			_, raw, err := conn.Read(connCtx)
			if err != nil {
				readErrCh <- err
				return
			}
			var frame streamFrame
			if json.Unmarshal(raw, &frame) != nil {
				continue
			}
			if disconnect := c.handleFrame(connCtx, conn, frame); disconnect {
				readErrCh <- errors.New("server requested disconnect")
				return
			}
		}
	}()

	select {
	case err := <-readErrCh:
		return time.Since(connectedAt), err
	case err := <-pingErrCh:
		return time.Since(connectedAt), err
	case <-ctx.Done():
		return time.Since(connectedAt), ctx.Err()
	}
}

func (c *wsClient) writeACK(ctx context.Context, conn *websocket.Conn, messageID string, code int, data string) error {
	if messageID == "" {
		return nil
	}
	if code == 0 {
		code = 200
	}
	msg := "OK"
	if code >= 400 {
		msg = "ERROR"
	}
	if data == "" {
		data = "{}"
	}
	raw, err := json.Marshal(streamResponse{
		Code: code,
		Headers: map[string]string{
			"contentType": "application/json",
			"messageId":   messageID,
		},
		Message: msg,
		Data:    data,
	})
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, defaultWriteTimeout)
	defer cancel()
	return conn.Write(wCtx, websocket.MessageText, raw)
}

// handleFrame processes an incoming DingTalk Stream frame. It returns true if the server
// requested a clean disconnect (triggering an immediate reconnect with a fresh ticket).
func (c *wsClient) handleFrame(ctx context.Context, conn *websocket.Conn, frame streamFrame) bool {
	msgID := frame.messageID()
	topic := frame.topic()

	switch strings.ToUpper(strings.TrimSpace(frame.Type)) {
	case "SYSTEM":
		switch strings.ToLower(strings.TrimSpace(topic)) {
		case "ping":
			// Echo the exact opaque payload back with matching messageId.
			if err := c.writeACK(ctx, conn, msgID, 200, frame.Data); err != nil {
				c.log("[channel:%s] dingtalk stream ping ack error: %v", c.channelName, err)
			}
		case "disconnect":
			_ = c.writeACK(ctx, conn, msgID, 200, "{}")
			c.log("[channel:%s] dingtalk stream received SYSTEM/disconnect; reconnecting", c.channelName)
			return true
		default:
			_ = c.writeACK(ctx, conn, msgID, 200, "{}")
		}
		return false

	case "CALLBACK":
		switch topic {
		case topicBotMessage:
			// Fast ACK so DingTalk does not redeliver while the agent turn runs.
			if err := c.writeACK(ctx, conn, msgID, 200, "{}"); err != nil {
				c.log("[channel:%s] dingtalk bot message ack error: %v", c.channelName, err)
			}
			if c.onBotMessage != nil {
				c.dispatchAsync(ctx, func(cbCtx context.Context) {
					c.onBotMessage(cbCtx, frame.Data)
				})
			}
		case topicCardCallback:
			if c.onCardCallback == nil {
				_ = c.writeACK(ctx, conn, msgID, 200, "{}")
				return false
			}
			// Execute card callback in a worker goroutine so the read loop stays responsive,
			// then send the ACK carrying the updated card response.
			c.dispatchAsync(ctx, func(cbCtx context.Context) {
				respData, code := c.onCardCallback(cbCtx, frame.Data)
				if err := c.writeACK(cbCtx, conn, msgID, code, respData); err != nil {
					c.log("[channel:%s] dingtalk card callback ack error: %v", c.channelName, err)
				}
			})
		default:
			_ = c.writeACK(ctx, conn, msgID, 200, "{}")
		}
		return false

	default:
		// Acknowledge unknown/EVENT frames cleanly so DingTalk does not retry indefinitely.
		if msgID != "" {
			_ = c.writeACK(ctx, conn, msgID, 200, "{}")
		}
		return false
	}
}

func (c *wsClient) dispatchAsync(ctx context.Context, fn func(context.Context)) {
	select {
	case c.cbSem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	c.cbWG.Add(1)
	go func() {
		defer c.cbWG.Done()
		defer func() { <-c.cbSem }()
		fn(ctx)
	}()
}

func appendTicketQuery(endpoint, ticket string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("ticket", ticket)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func jitterDuration(base time.Duration) time.Duration {
	if base <= 0 {
		return time.Second
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	// ±20% jitter
	frac := float64(binary.BigEndian.Uint32(b[:])) / float64(1<<32)
	factor := 0.8 + 0.4*frac
	return time.Duration(float64(base) * factor)
}
