package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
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
	total     int
	parts     [][]byte
	received  int
	updatedAt time.Time
}

// wsClient manages Feishu/Lark WebSocket long-connection lifecycle with ping/pong,
// multi-part frame reassembly, immediate ACK, and exponential reconnect backoff.
type wsClient struct {
	baseURL    string
	appID      string
	appSecret  string
	httpClient *http.Client
	onData     func(ctx context.Context, msgType string, payload []byte) ([]byte, error)

	mu        sync.Mutex
	conn      *websocket.Conn
	writeMu   sync.Mutex
	chunks    map[string]*frameChunkBuf
	pingSec   int
	serviceID int32
}

func newWSClient(baseURL, appID, appSecret string, httpClient *http.Client, onData func(ctx context.Context, msgType string, payload []byte) ([]byte, error)) *wsClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &wsClient{
		baseURL:    baseURL,
		appID:      appID,
		appSecret:  appSecret,
		httpClient: httpClient,
		onData:     onData,
		chunks:     make(map[string]*frameChunkBuf),
		pingSec:    120,
	}
}

func (c *wsClient) Run(ctx context.Context) error {
	backoff := 2 * time.Second
	const maxBackoff = 60 * time.Second

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := c.connectAndServe(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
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

func (c *wsClient) fetchEndpoint(ctx context.Context) (string, wsClientConfig, error) {
	body, _ := json.Marshal(map[string]string{
		"AppID":     c.appID,
		"AppSecret": c.appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/callback/ws/endpoint", bytes.NewReader(body))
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
		return "", wsClientConfig{}, fmt.Errorf("feishu ws endpoint HTTP %d: %s", resp.StatusCode, string(raw))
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

func (c *wsClient) connectAndServe(ctx context.Context) error {
	wsURL, cfg, err := c.fetchEndpoint(ctx)
	if err != nil {
		return err
	}

	var svcID int32
	if u, perr := url.Parse(wsURL); perr == nil {
		if sid, serr := strconv.ParseInt(u.Query().Get("service_id"), 10, 32); serr == nil {
			svcID = int32(sid)
		}
	}

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return fmt.Errorf("feishu ws dial: %w", err)
	}
	conn.SetReadLimit(16 << 20) // 16 MiB max frame

	c.mu.Lock()
	c.conn = conn
	c.serviceID = svcID
	if cfg.PingInterval > 0 {
		c.pingSec = cfg.PingInterval
	}
	pingDur := time.Duration(c.pingSec) * time.Second
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	// Periodic ping loop.
	go func() {
		ticker := time.NewTicker(pingDur)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				c.mu.Lock()
				sid := c.serviceID
				c.mu.Unlock()
				ping := &Frame{
					Service: sid,
					Method:  FrameMethodControl,
					Headers: []Header{{Key: "type", Value: "ping"}},
				}
				if err := c.writeFrame(connCtx, conn, ping); err != nil {
					cancelConn()
					return
				}
			}
		}
	}()

	for {
		_, data, err := conn.Read(connCtx)
		if err != nil {
			return err
		}
		frame, err := UnmarshalFrame(data)
		if err != nil {
			continue
		}
		switch frame.Method {
		case FrameMethodControl:
			if frame.GetHeader("type") == "pong" && len(frame.Payload) > 0 {
				var updated wsClientConfig
				if json.Unmarshal(frame.Payload, &updated) == nil && updated.PingInterval > 0 {
					c.mu.Lock()
					c.pingSec = updated.PingInterval
					c.mu.Unlock()
				}
			}
		case FrameMethodData:
			go c.handleDataFrame(connCtx, conn, frame)
		}
	}
}

func (c *wsClient) handleDataFrame(ctx context.Context, conn *websocket.Conn, frame *Frame) {
	msgType := frame.GetHeader("type")
	msgID := frame.GetHeader("message_id")
	payload := frame.Payload

	// Reassemble multi-part frames when sum > 1.
	if sumStr := frame.GetHeader("sum"); sumStr != "" {
		sum, _ := strconv.Atoi(sumStr)
		seq, _ := strconv.Atoi(frame.GetHeader("seq"))
		if sum > 1 && msgID != "" {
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
	_ = c.writeFrame(ctx, conn, reply)
}

func (c *wsClient) combineChunk(msgID string, sum, seq int, part []byte) ([]byte, bool) {
	if seq < 0 || seq >= sum {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if len(c.chunks) > 256 {
		for k, v := range c.chunks {
			if now.Sub(v.updatedAt) > 30*time.Second {
				delete(c.chunks, k)
			}
		}
	}
	buf, ok := c.chunks[msgID]
	if !ok || buf.total != sum {
		buf = &frameChunkBuf{total: sum, parts: make([][]byte, sum)}
		c.chunks[msgID] = buf
	}
	if buf.parts[seq] == nil {
		buf.parts[seq] = append([]byte(nil), part...)
		buf.received++
	}
	buf.updatedAt = now
	if buf.received < sum {
		return nil, false
	}
	delete(c.chunks, msgID)
	var out bytes.Buffer
	for _, p := range buf.parts {
		out.Write(p)
	}
	return out.Bytes(), true
}

func (c *wsClient) writeFrame(ctx context.Context, conn *websocket.Conn, f *Frame) error {
	raw := f.Marshal()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(wCtx, websocket.MessageBinary, raw)
}
