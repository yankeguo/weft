package wecom

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/yankeguo/weft/internal/config"
)

const (
	cmdSubscribe         = "aibot_subscribe"
	cmdPing              = "ping"
	cmdMsgCallback       = "aibot_msg_callback"
	cmdEventCallback     = "aibot_event_callback"
	cmdRespondMsg        = "aibot_respond_msg"
	cmdRespondWelcomeMsg = "aibot_respond_welcome_msg"
	cmdRespondUpdateMsg  = "aibot_respond_update_msg"
	cmdSendMsg           = "aibot_send_msg"
	cmdUploadMediaInit   = "aibot_upload_media_init"
	cmdUploadMediaChunk  = "aibot_upload_media_chunk"
	cmdUploadMediaFinish = "aibot_upload_media_finish"

	defaultPingInterval    = 30 * time.Second
	defaultDialTimeout     = 15 * time.Second
	defaultRequestTimeout  = 20 * time.Second
	defaultWriteTimeout    = 15 * time.Second
	defaultInitialBackoff  = 2 * time.Second
	defaultMaxBackoff      = 60 * time.Second
	defaultHealthyUptime   = 10 * time.Second
	maxCallbackConcurrency = 32

	mediaUploadChunkSize = 512 * 1024 // 512 KiB raw per chunk before Base64
	maxUploadImageBytes  = 10 * 1024 * 1024
	maxUploadFileBytes   = 20 * 1024 * 1024
	maxUploadChunks      = 100
)

type wsHeaders struct {
	ReqID string `json:"req_id,omitempty"`
}

// wsFrame is the JSON envelope exchanged over WeCom AI Bot's WebSocket long connection.
type wsFrame struct {
	Cmd     string          `json:"cmd,omitempty"`
	Headers wsHeaders       `json:"headers,omitempty"`
	Body    json.RawMessage `json:"body,omitempty"`
	ErrCode int             `json:"errcode,omitempty"`
	ErrMsg  string          `json:"errmsg,omitempty"`
}

// wsSession binds a single WebSocket connection with its own serialized writer and
// pending req_id table so reconnects can never mix pending channels across generations.
type wsSession struct {
	conn    *websocket.Conn
	writeMu sync.Mutex

	mu      sync.Mutex
	pending map[string]chan wsFrame
	closed  bool
}

func newWSSession(conn *websocket.Conn) *wsSession {
	return &wsSession{
		conn:    conn,
		pending: make(map[string]chan wsFrame),
	}
}

func (s *wsSession) close(code websocket.StatusCode, reason string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	for id, ch := range s.pending {
		close(ch)
		delete(s.pending, id)
	}
	s.mu.Unlock()
	return s.conn.Close(code, reason)
}

func (s *wsSession) send(ctx context.Context, cmd, reqID string, body any) error {
	if reqID == "" {
		reqID = generateReqID(cmd)
	}
	payload := map[string]any{
		"cmd":     cmd,
		"headers": map[string]string{"req_id": reqID},
	}
	if body != nil {
		payload["body"] = body
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("wecom websocket closed")
	}
	s.mu.Unlock()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, defaultWriteTimeout)
	defer cancel()
	return s.conn.Write(wCtx, websocket.MessageText, raw)
}

func (s *wsSession) request(ctx context.Context, cmd, reqID string, body any, defaultTimeout time.Duration) (wsFrame, error) {
	if reqID == "" {
		reqID = generateReqID(cmd)
	}
	reqCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && defaultTimeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}

	ch := make(chan wsFrame, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return wsFrame{}, errors.New("wecom websocket closed")
	}
	s.pending[reqID] = ch
	s.mu.Unlock()

	if err := s.send(reqCtx, cmd, reqID, body); err != nil {
		s.mu.Lock()
		if cur, ok := s.pending[reqID]; ok && cur == ch {
			delete(s.pending, reqID)
		}
		s.mu.Unlock()
		return wsFrame{}, err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return wsFrame{}, errors.New("wecom websocket closed while awaiting response")
		}
		return resp, nil
	case <-reqCtx.Done():
		s.mu.Lock()
		if cur, ok := s.pending[reqID]; ok && cur == ch {
			delete(s.pending, reqID)
		}
		s.mu.Unlock()
		return wsFrame{}, reqCtx.Err()
	}
}

func (s *wsSession) deliver(frame wsFrame) bool {
	if frame.Headers.ReqID == "" {
		return false
	}
	s.mu.Lock()
	ch, ok := s.pending[frame.Headers.ReqID]
	if ok {
		delete(s.pending, frame.Headers.ReqID)
	}
	s.mu.Unlock()
	if ok {
		ch <- frame
		return true
	}
	return false
}

// wsClient manages the WeCom AI Bot WebSocket long connection (auth, heartbeat,
// request/response correlation by req_id, chunked media upload, and reconnect backoff).
type wsClient struct {
	channelName string
	wsURL       string
	botID       string
	secret      string
	httpClient  *http.Client
	onCallback  func(ctx context.Context, frame wsFrame)

	pingInterval   time.Duration
	dialTimeout    time.Duration
	requestTimeout time.Duration
	initialBackoff time.Duration
	maxBackoff     time.Duration
	healthyUptime  time.Duration

	mu        sync.Mutex
	active    *wsSession
	cancelRun context.CancelFunc
	closed    bool
	logf      func(format string, args ...any)

	cbSem chan struct{}
	cbWG  sync.WaitGroup
}

func newWSClient(channelName, wsURL, botID, secret string, httpClient *http.Client, onCallback func(context.Context, wsFrame)) *wsClient {
	return &wsClient{
		channelName:    channelName,
		wsURL:          wsURL,
		botID:          botID,
		secret:         secret,
		httpClient:     httpClient,
		onCallback:     onCallback,
		pingInterval:   defaultPingInterval,
		dialTimeout:    defaultDialTimeout,
		requestTimeout: defaultRequestTimeout,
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

func (c *wsClient) activeSession() *wsSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active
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
		// Reset backoff only after a healthy authenticated session (>= healthyUptime) so an
		// immediate server disconnect (e.g. duplicate bot_id connection) still backs off cleanly.
		if err == nil || uptime >= healthyUptime {
			backoff = c.initialBackoff
			if backoff <= 0 {
				backoff = defaultInitialBackoff
			}
		}
		wait := jitterDuration(backoff)
		if err != nil {
			c.log("[channel:%s] wecom ws disconnected (%v); reconnecting in %s", c.channelName, err, wait.Round(time.Millisecond))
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
	sess := c.active
	c.active = nil
	c.mu.Unlock()

	if cancelRun != nil {
		cancelRun()
	}
	var err error
	if sess != nil {
		err = sess.close(websocket.StatusNormalClosure, "shutdown")
	}
	c.cbWG.Wait()
	return err
}

func (c *wsClient) connectAndServe(ctx context.Context) (time.Duration, error) {
	dialOpts := &websocket.DialOptions{}
	if c.httpClient != nil {
		dialOpts.HTTPClient = c.httpClient
	}
	dialTimeout := c.dialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, dialTimeout)
	conn, _, err := websocket.Dial(dialCtx, c.wsURL, dialOpts)
	dialCancel()
	if err != nil {
		return 0, fmt.Errorf("wecom ws dial %s: %w", config.RedactURL(c.wsURL), err)
	}
	conn.SetReadLimit(16 << 20)

	sess := newWSSession(conn)
	connCtx, cancelConn := context.WithCancel(ctx)
	var connWG sync.WaitGroup

	defer func() {
		cancelConn()
		c.mu.Lock()
		if c.active == sess {
			c.active = nil
		}
		c.mu.Unlock()
		_ = sess.close(websocket.StatusNormalClosure, "")
		connWG.Wait()
	}()

	// Start read loop first so subscribe ACK can be received.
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
			var frame wsFrame
			if json.Unmarshal(raw, &frame) != nil {
				continue
			}
			// Incoming push callbacks carry a cmd (aibot_msg_callback / aibot_event_callback);
			// responses to our requests carry a matching headers.req_id.
			if frame.Cmd == cmdMsgCallback || frame.Cmd == cmdEventCallback {
				c.dispatchCallback(connCtx, frame)
				continue
			}
			if !sess.deliver(frame) && frame.ErrCode != 0 {
				c.log("[channel:%s] wecom ws async error response (req_id=%s, errcode=%d): %s",
					c.channelName, frame.Headers.ReqID, frame.ErrCode, frame.ErrMsg)
			}
		}
	}()

	// Authenticate with aibot_subscribe BEFORE publishing sess to c.active so concurrent
	// callers never write frames onto an unauthenticated socket.
	authCtx, authCancel := context.WithTimeout(connCtx, 15*time.Second)
	ack, err := sess.request(authCtx, cmdSubscribe, "", map[string]string{
		"bot_id": c.botID,
		"secret": c.secret,
	}, c.requestTimeout)
	authCancel()
	if err != nil {
		return 0, fmt.Errorf("wecom aibot_subscribe: %w", err)
	}
	if ack.ErrCode != 0 {
		return 0, fmt.Errorf("wecom aibot_subscribe failed (%d): %s", ack.ErrCode, ack.ErrMsg)
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, context.Canceled
	}
	c.active = sess
	c.mu.Unlock()

	subscribedAt := time.Now()
	c.log("[channel:%s] wecom ws connected and subscribed (%s)", c.channelName, config.RedactURL(c.wsURL))

	// Periodic heartbeat ping loop (default 30s).
	pingInterval := c.pingInterval
	if pingInterval <= 0 {
		pingInterval = defaultPingInterval
	}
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
				pAck, perr := sess.request(pCtx, cmdPing, "", nil, 10*time.Second)
				pCancel()
				if perr != nil {
					if connCtx.Err() == nil {
						c.log("[channel:%s] wecom ws ping failed: %v", c.channelName, perr)
					}
					cancelConn()
					return
				}
				if pAck.ErrCode != 0 {
					c.log("[channel:%s] wecom ws ping rejected (%d): %s", c.channelName, pAck.ErrCode, pAck.ErrMsg)
					cancelConn()
					return
				}
			}
		}
	}()

	select {
	case <-ctx.Done():
		return time.Since(subscribedAt), ctx.Err()
	case err := <-readErrCh:
		return time.Since(subscribedAt), err
	}
}

func (c *wsClient) dispatchCallback(connCtx context.Context, frame wsFrame) {
	if c.onCallback == nil {
		return
	}
	select {
	case c.cbSem <- struct{}{}:
	case <-connCtx.Done():
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		<-c.cbSem
		return
	}
	c.cbWG.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.cbWG.Done()
		defer func() { <-c.cbSem }()
		defer func() {
			if rec := recover(); rec != nil {
				c.log("[channel:%s] recovered panic in wecom ws callback (%s): %v", c.channelName, frame.Cmd, rec)
			}
		}()
		c.onCallback(connCtx, frame)
	}()
}

// Send writes a JSON command frame to the active authenticated WebSocket without waiting for an ACK.
func (c *wsClient) Send(ctx context.Context, cmd, reqID string, body any) error {
	sess := c.activeSession()
	if sess == nil {
		return errors.New("wecom websocket not connected")
	}
	return sess.send(ctx, cmd, reqID, body)
}

// Request sends a command frame and awaits the correlated response frame matching req_id.
// Applies a default timeout if ctx has no deadline so dropped ACKs can never hang a thread.
func (c *wsClient) Request(ctx context.Context, cmd, reqID string, body any) (wsFrame, error) {
	sess := c.activeSession()
	if sess == nil {
		return wsFrame{}, errors.New("wecom websocket not connected")
	}
	return sess.request(ctx, cmd, reqID, body, c.requestTimeout)
}

// RespondStream sends a streaming update (finish=false) or final completion (finish=true)
// correlated to the incoming aibot_msg_callback's req_id.
func (c *wsClient) RespondStream(ctx context.Context, reqID, streamID, content string, finish bool) error {
	return c.Send(ctx, cmdRespondMsg, reqID, map[string]any{
		"msgtype": "stream",
		"stream": map[string]any{
			"id":      streamID,
			"finish":  finish,
			"content": content,
		},
	})
}

// RespondWelcome sends a welcome text message on enter_chat event.
func (c *wsClient) RespondWelcome(ctx context.Context, reqID, text string) error {
	return c.Send(ctx, cmdRespondWelcomeMsg, reqID, map[string]any{
		"msgtype": "text",
		"text":    map[string]string{"content": text},
	})
}

// RespondUpdateCard updates a template_card in-place in response to template_card_event.
func (c *wsClient) RespondUpdateCard(ctx context.Context, reqID string, card map[string]any) error {
	return c.Send(ctx, cmdRespondUpdateMsg, reqID, map[string]any{
		"response_type": "update_template_card",
		"template_card": card,
	})
}

// SendProactive pushes a message proactively to chatID (userid with chat_type=1 for DM,
// group chatid with chat_type=2 for group chat) without mutating body.
func (c *wsClient) SendProactive(ctx context.Context, chatID string, isGroup bool, body map[string]any) error {
	chatType := 1
	if isGroup {
		chatType = 2
	}
	payload := maps.Clone(body)
	if payload == nil {
		payload = make(map[string]any, 2)
	}
	payload["chatid"] = chatID
	payload["chat_type"] = chatType
	resp, err := c.Request(ctx, cmdSendMsg, "", payload)
	if err != nil {
		return err
	}
	if resp.ErrCode != 0 {
		return fmt.Errorf("wecom aibot_send_msg error %d: %s", resp.ErrCode, resp.ErrMsg)
	}
	return nil
}

// UploadMedia uploads media over WebSocket using WeCom's 3-step chunked protocol:
// aibot_upload_media_init -> aibot_upload_media_chunk (<=512KiB) -> aibot_upload_media_finish.
func (c *wsClient) UploadMedia(ctx context.Context, mediaType, filename string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("media payload is empty")
	}
	if mediaType == "image" && len(data) > maxUploadImageBytes {
		return "", fmt.Errorf("image size %d bytes exceeds WeCom 10 MiB limit", len(data))
	}
	if len(data) > maxUploadFileBytes {
		return "", fmt.Errorf("media size %d bytes exceeds WeCom 20 MiB limit", len(data))
	}
	totalChunks := (len(data) + mediaUploadChunkSize - 1) / mediaUploadChunkSize
	if totalChunks > maxUploadChunks {
		return "", fmt.Errorf("media requires %d chunks (exceeds WeCom limit of %d)", totalChunks, maxUploadChunks)
	}
	sum := md5.Sum(data)

	initResp, err := c.Request(ctx, cmdUploadMediaInit, "", map[string]any{
		"type":         mediaType,
		"filename":     filename,
		"total_size":   len(data),
		"total_chunks": totalChunks,
		"md5":          hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return "", fmt.Errorf("upload media init: %w", err)
	}
	if initResp.ErrCode != 0 {
		return "", fmt.Errorf("upload media init error %d: %s", initResp.ErrCode, initResp.ErrMsg)
	}
	var initBody struct {
		UploadID string `json:"upload_id"`
	}
	if err := json.Unmarshal(initResp.Body, &initBody); err != nil || initBody.UploadID == "" {
		return "", fmt.Errorf("upload media init missing upload_id (body=%s)", string(initResp.Body))
	}

	for idx := 0; idx < totalChunks; idx++ {
		start := idx * mediaUploadChunkSize
		end := min(start+mediaUploadChunkSize, len(data))
		chunkResp, err := c.Request(ctx, cmdUploadMediaChunk, "", map[string]any{
			"upload_id":   initBody.UploadID,
			"chunk_index": idx,
			"base64_data": base64.StdEncoding.EncodeToString(data[start:end]),
		})
		if err != nil {
			return "", fmt.Errorf("upload media chunk %d/%d: %w", idx+1, totalChunks, err)
		}
		if chunkResp.ErrCode != 0 {
			return "", fmt.Errorf("upload media chunk %d error %d: %s", idx, chunkResp.ErrCode, chunkResp.ErrMsg)
		}
	}

	finResp, err := c.Request(ctx, cmdUploadMediaFinish, "", map[string]any{
		"upload_id": initBody.UploadID,
	})
	if err != nil {
		return "", fmt.Errorf("upload media finish: %w", err)
	}
	if finResp.ErrCode != 0 {
		return "", fmt.Errorf("upload media finish error %d: %s", finResp.ErrCode, finResp.ErrMsg)
	}
	var finBody struct {
		MediaID string `json:"media_id"`
	}
	if err := json.Unmarshal(finResp.Body, &finBody); err != nil || finBody.MediaID == "" {
		return "", fmt.Errorf("upload media finish missing media_id (body=%s)", string(finResp.Body))
	}
	return finBody.MediaID, nil
}

func jitterDuration(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	// Apply +-20% jitter using crypto/rand so reconnect waves desynchronize.
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return base
	}
	frac := float64(binary.BigEndian.Uint64(b[:])) / float64(^uint64(0)) // [0.0, 1.0]
	factor := 0.8 + 0.4*frac
	return time.Duration(float64(base) * factor)
}

func generateReqID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}
