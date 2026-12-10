package wecom

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	cmdSubscribe          = "aibot_subscribe"
	cmdPing               = "ping"
	cmdMsgCallback        = "aibot_msg_callback"
	cmdEventCallback      = "aibot_event_callback"
	cmdRespondMsg         = "aibot_respond_msg"
	cmdRespondWelcomeMsg  = "aibot_respond_welcome_msg"
	cmdRespondUpdateMsg   = "aibot_respond_update_msg"
	cmdSendMsg            = "aibot_send_msg"
	cmdUploadMediaInit    = "aibot_upload_media_init"
	cmdUploadMediaChunk   = "aibot_upload_media_chunk"
	cmdUploadMediaFinish  = "aibot_upload_media_finish"

	defaultPingInterval  = 30 * time.Second
	mediaUploadChunkSize = 512 * 1024 // 512 KiB raw per chunk before Base64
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

// wsClient manages the WeCom AI Bot WebSocket long connection (auth, heartbeat,
// request/response correlation by req_id, chunked media upload, and reconnect backoff).
type wsClient struct {
	wsURL      string
	botID      string
	secret     string
	httpClient *http.Client
	onCallback func(ctx context.Context, frame wsFrame)

	mu      sync.Mutex
	conn    *websocket.Conn
	writeMu sync.Mutex
	pending map[string]chan wsFrame
}

func newWSClient(wsURL, botID, secret string, httpClient *http.Client, onCallback func(context.Context, wsFrame)) *wsClient {
	return &wsClient{
		wsURL:      wsURL,
		botID:      botID,
		secret:     secret,
		httpClient: httpClient,
		onCallback: onCallback,
		pending:    make(map[string]chan wsFrame),
	}
}

func (c *wsClient) Run(ctx context.Context) error {
	backoff := 2 * time.Second
	const maxBackoff = 60 * time.Second

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		uptime, err := c.connectAndServe(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Reset backoff only after a healthy authenticated session (>= 10s) so an immediate
		// server disconnect (e.g., duplicate bot_id connection) still backs off cleanly.
		if err == nil || uptime >= 10*time.Second {
			backoff = 2 * time.Second
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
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
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		return conn.Close(websocket.StatusNormalClosure, "shutdown")
	}
	return nil
}

func (c *wsClient) connectAndServe(ctx context.Context) (time.Duration, error) {
	dialOpts := &websocket.DialOptions{}
	if c.httpClient != nil {
		dialOpts.HTTPClient = c.httpClient
	}
	conn, _, err := websocket.Dial(ctx, c.wsURL, dialOpts)
	if err != nil {
		return 0, fmt.Errorf("wecom ws dial %s: %w", c.wsURL, err)
	}
	conn.SetReadLimit(16 << 20)

	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	// Start read loop first so subscribe ACK can be received.
	readErrCh := make(chan error, 1)
	go func() {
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
				if c.onCallback != nil {
					go c.onCallback(connCtx, frame)
				}
				continue
			}
			if frame.Headers.ReqID != "" {
				c.mu.Lock()
				ch, ok := c.pending[frame.Headers.ReqID]
				if ok {
					delete(c.pending, frame.Headers.ReqID)
				}
				c.mu.Unlock()
				if ok {
					ch <- frame
				}
			}
		}
	}()

	// Authenticate with aibot_subscribe.
	authCtx, authCancel := context.WithTimeout(connCtx, 15*time.Second)
	ack, err := c.Request(authCtx, cmdSubscribe, "", map[string]string{
		"bot_id": c.botID,
		"secret": c.secret,
	})
	authCancel()
	if err != nil {
		return 0, fmt.Errorf("wecom aibot_subscribe: %w", err)
	}
	if ack.ErrCode != 0 {
		return 0, fmt.Errorf("wecom aibot_subscribe failed (%d): %s", ack.ErrCode, ack.ErrMsg)
	}
	subscribedAt := time.Now()

	// Periodic heartbeat ping loop (30s).
	go func() {
		ticker := time.NewTicker(defaultPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				pCtx, pCancel := context.WithTimeout(connCtx, 10*time.Second)
				_, perr := c.Request(pCtx, cmdPing, "", nil)
				pCancel()
				if perr != nil {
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

// Send writes a JSON command frame to the active WebSocket without waiting for an ACK.
func (c *wsClient) Send(ctx context.Context, cmd, reqID string, body any) error {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return errors.New("wecom websocket not connected")
	}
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

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return conn.Write(wCtx, websocket.MessageText, raw)
}

// Request sends a command frame and awaits the correlated response frame matching req_id.
func (c *wsClient) Request(ctx context.Context, cmd, reqID string, body any) (wsFrame, error) {
	if reqID == "" {
		reqID = generateReqID(cmd)
	}
	ch := make(chan wsFrame, 1)
	c.mu.Lock()
	if c.conn == nil {
		c.mu.Unlock()
		return wsFrame{}, errors.New("wecom websocket not connected")
	}
	c.pending[reqID] = ch
	c.mu.Unlock()

	if err := c.Send(ctx, cmd, reqID, body); err != nil {
		c.mu.Lock()
		delete(c.pending, reqID)
		c.mu.Unlock()
		return wsFrame{}, err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return wsFrame{}, errors.New("wecom websocket closed while awaiting response")
		}
		return resp, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, reqID)
		c.mu.Unlock()
		return wsFrame{}, ctx.Err()
	}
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
// group chatid with chat_type=2 for group chat).
func (c *wsClient) SendProactive(ctx context.Context, chatID string, isGroup bool, body map[string]any) error {
	chatType := 1
	if isGroup {
		chatType = 2
	}
	body["chatid"] = chatID
	body["chat_type"] = chatType
	resp, err := c.Request(ctx, cmdSendMsg, "", body)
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
	totalChunks := (len(data) + mediaUploadChunkSize - 1) / mediaUploadChunkSize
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

func generateReqID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}
