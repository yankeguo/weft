package feishu

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/session"
)

const (
	feishuMaxImageUploadBytes = 10 << 20 // Feishu im/v1/images 10 MiB limit
	feishuMaxFileUploadBytes  = 30 << 20 // Feishu im/v1/files 30 MiB limit

	feishuErrCodeInvalidTenantToken = 99991663
	feishuErrCodeInvalidAppToken    = 99991664
	feishuErrCodeRateLimit          = 99991400

	feishuErrCodeMsgNotFound = 230002
	feishuErrCodeMsgRecalled = 230011
	feishuErrCodeMsgDeleted  = 230013

	feishuDefaultRequestTimeout = 30 * time.Second
	feishuAuthFetchTimeout      = 15 * time.Second
	feishuMaxTransientRetries   = 2
	feishuDefaultRetryBase      = 250 * time.Millisecond
	feishuMaxRetryWait          = 10 * time.Second
)

type tokenFetch struct {
	done  chan struct{}
	token string
	err   error
}

// apiClient is a lightweight zero-SDK REST client for Feishu/Lark Open APIs.
type apiClient struct {
	baseURL        string
	appID          string
	appSecret      string
	httpClient     *http.Client
	retryBaseDelay time.Duration

	baseCtx    context.Context
	cancelBase context.CancelFunc

	tokMu       sync.Mutex
	token       string
	tokenUntil  time.Time
	tokInflight *tokenFetch
}

func newAPIClient(baseURL, appID, appSecret string, httpClient *http.Client) *apiClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: feishuDefaultRequestTimeout}
	}
	baseCtx, cancelBase := context.WithCancel(context.Background())
	return &apiClient{
		baseURL:        strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		appID:          appID,
		appSecret:      appSecret,
		httpClient:     httpClient,
		retryBaseDelay: feishuDefaultRetryBase,
		baseCtx:        baseCtx,
		cancelBase:     cancelBase,
	}
}

func (a *apiClient) Close() {
	if a.cancelBase != nil {
		a.cancelBase()
	}
}

func (a *apiClient) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if a.httpClient.Timeout > 0 {
		return ctx, func() {}
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, feishuDefaultRequestTimeout)
}

func (a *apiClient) invalidateToken(badToken string) {
	a.tokMu.Lock()
	if a.token == badToken {
		a.token = ""
		a.tokenUntil = time.Time{}
	}
	a.tokMu.Unlock()
}

// getTenantToken returns a cached tenant_access_token or coalesces concurrent refreshes
// without holding tokMu across network I/O or tying shared refreshes to one caller's ctx.
func (a *apiClient) getTenantToken(ctx context.Context) (string, error) {
	a.tokMu.Lock()
	if a.token != "" && time.Now().Before(a.tokenUntil) {
		tok := a.token
		a.tokMu.Unlock()
		return tok, nil
	}
	inflight := a.tokInflight
	if inflight == nil {
		inflight = &tokenFetch{done: make(chan struct{})}
		a.tokInflight = inflight
		a.tokMu.Unlock()

		go func() {
			fetchCtx, cancel := context.WithTimeout(a.baseCtx, feishuAuthFetchTimeout)
			defer cancel()
			tok, ttl, err := a.fetchTenantToken(fetchCtx)

			a.tokMu.Lock()
			if err == nil && tok != "" && ttl > 0 {
				a.token = tok
				a.tokenUntil = time.Now().Add(ttl)
			}
			if a.tokInflight == inflight {
				a.tokInflight = nil
			}
			a.tokMu.Unlock()

			inflight.token = tok
			inflight.err = err
			close(inflight.done)
		}()
	} else {
		a.tokMu.Unlock()
	}

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-inflight.done:
		return inflight.token, inflight.err
	}
}

func (a *apiClient) fetchTenantToken(ctx context.Context) (string, time.Duration, error) {
	body, _ := json.Marshal(map[string]string{
		"app_id":     a.appID,
		"app_secret": a.appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("feishu auth: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, fmt.Errorf("read feishu auth response: %w", err)
	}

	var parsed struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int    `json:"expire"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		if resp.StatusCode >= 400 {
			return "", 0, fmt.Errorf("feishu auth HTTP %d: %s", resp.StatusCode, truncateErrSnippet(raw))
		}
		return "", 0, fmt.Errorf("parse feishu auth response: %w", err)
	}
	if resp.StatusCode >= 400 || parsed.Code != 0 || parsed.TenantAccessToken == "" {
		if parsed.Code != 0 {
			return "", 0, fmt.Errorf("feishu auth failed (code=%d): %s", parsed.Code, parsed.Msg)
		}
		if resp.StatusCode >= 400 {
			return "", 0, fmt.Errorf("feishu auth HTTP %d: %s", resp.StatusCode, truncateErrSnippet(raw))
		}
		return "", 0, fmt.Errorf("feishu auth returned empty tenant_access_token")
	}

	// Never cache a token longer than Feishu's reported expire duration.
	var ttl time.Duration
	switch {
	case parsed.Expire > 600:
		ttl = time.Duration(parsed.Expire)*time.Second - 5*time.Minute
	case parsed.Expire >= 2:
		ttl = time.Duration(parsed.Expire/2) * time.Second
	default:
		ttl = 0
	}
	return parsed.TenantAccessToken, ttl, nil
}

type apiError struct {
	StatusCode int
	Code       int
	Msg        string
}

func (e *apiError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("feishu api error %d: %s", e.Code, e.Msg)
	}
	if e.StatusCode != 0 {
		return fmt.Sprintf("feishu HTTP %d: %s", e.StatusCode, e.Msg)
	}
	return fmt.Sprintf("feishu api error: %s", e.Msg)
}

func isTokenExpiredError(statusCode, apiCode int) bool {
	return statusCode == http.StatusUnauthorized ||
		apiCode == feishuErrCodeInvalidTenantToken ||
		apiCode == feishuErrCodeInvalidAppToken
}

func isRateLimitOrTransient(statusCode, apiCode int) bool {
	return statusCode == http.StatusTooManyRequests ||
		apiCode == feishuErrCodeRateLimit ||
		(statusCode >= 500 && statusCode <= 599)
}

func isNotFoundOrRecalled(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	return ae.StatusCode == http.StatusNotFound ||
		ae.Code == feishuErrCodeMsgNotFound ||
		ae.Code == feishuErrCodeMsgRecalled ||
		ae.Code == feishuErrCodeMsgDeleted
}

func (a *apiClient) retryWait(resp *http.Response, attempt int) time.Duration {
	if resp != nil {
		if resetStr := strings.TrimSpace(resp.Header.Get("x-ogw-ratelimit-reset")); resetStr != "" {
			if sec, err := strconv.Atoi(resetStr); err == nil && sec > 0 {
				d := time.Duration(sec) * time.Second
				if d > feishuMaxRetryWait {
					d = feishuMaxRetryWait
				}
				return d
			}
		}
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if sec, err := strconv.Atoi(ra); err == nil && sec > 0 {
				d := time.Duration(sec) * time.Second
				if d > feishuMaxRetryWait {
					d = feishuMaxRetryWait
				}
				return d
			}
			if t, err := http.ParseTime(ra); err == nil {
				if d := time.Until(t); d > 0 {
					if d > feishuMaxRetryWait {
						d = feishuMaxRetryWait
					}
					return d
				}
			}
		}
	}
	base := a.retryBaseDelay
	if base <= 0 {
		base = feishuDefaultRetryBase
	}
	d := base << attempt
	if d > feishuMaxRetryWait {
		d = feishuMaxRetryWait
	}
	if jitterSpan := d / 4; jitterSpan > 0 {
		d += time.Duration(mathrand.Int64N(int64(jitterSpan)))
	}
	return d
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (a *apiClient) doJSON(ctx context.Context, method, path string, payload any, out any) error {
	raw, err := a.doJSONRaw(ctx, method, path, payload)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("parse feishu response: %w", err)
	}
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decode feishu data: %w", err)
		}
	}
	return nil
}

// doJSONRaw executes an authenticated JSON request with automatic single token-refresh
// retry on 401/99991663/99991664 and bounded backoff retries on 429/99991400/5xx.
func (a *apiClient) doJSONRaw(ctx context.Context, method, path string, payload any) ([]byte, error) {
	var bodyBytes []byte
	if payload != nil {
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}

	refreshedToken := false
	transientAttempts := 0
	for {
		tok, err := a.getTenantToken(ctx)
		if err != nil {
			return nil, err
		}

		reqCtx, cancel := a.requestContext(ctx)
		var body io.Reader
		if bodyBytes != nil {
			body = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(reqCtx, method, a.baseURL+path, body)
		if err != nil {
			cancel()
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}

		resp, err := a.httpClient.Do(req)
		if err != nil {
			cancel()
			return nil, err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		cancel()
		if rerr != nil {
			return nil, rerr
		}

		var env struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		parsedOK := json.Unmarshal(raw, &env) == nil

		if isTokenExpiredError(resp.StatusCode, env.Code) && !refreshedToken {
			a.invalidateToken(tok)
			refreshedToken = true
			continue
		}
		if isRateLimitOrTransient(resp.StatusCode, env.Code) && transientAttempts < feishuMaxTransientRetries {
			wait := a.retryWait(resp, transientAttempts)
			transientAttempts++
			if err := sleepWithContext(ctx, wait); err != nil {
				return nil, err
			}
			continue
		}

		if resp.StatusCode >= 400 {
			if parsedOK && env.Code != 0 {
				return nil, &apiError{StatusCode: resp.StatusCode, Code: env.Code, Msg: env.Msg}
			}
			return nil, &apiError{
				StatusCode: resp.StatusCode,
				Msg:        fmt.Sprintf("%s %s: %s", method, path, truncateErrSnippet(raw)),
			}
		}
		if !parsedOK {
			return nil, fmt.Errorf("parse feishu response: %s", truncateErrSnippet(raw))
		}
		if env.Code != 0 {
			return nil, &apiError{StatusCode: resp.StatusCode, Code: env.Code, Msg: env.Msg}
		}
		return raw, nil
	}
}

func (a *apiClient) doMultipart(ctx context.Context, path string, fields map[string]string, fileField, filename string, data []byte, out any) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return fmt.Errorf("write multipart field %s: %w", k, err)
		}
	}
	fw, err := mw.CreateFormFile(fileField, filename)
	if err != nil {
		return err
	}
	if _, err := fw.Write(data); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}
	bodyBytes := buf.Bytes()
	contentType := mw.FormDataContentType()

	refreshedToken := false
	transientAttempts := 0
	for {
		tok, err := a.getTenantToken(ctx)
		if err != nil {
			return err
		}

		reqCtx, cancel := a.requestContext(ctx)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, a.baseURL+path, bytes.NewReader(bodyBytes))
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", contentType)

		resp, err := a.httpClient.Do(req)
		if err != nil {
			cancel()
			return err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		cancel()
		if rerr != nil {
			return rerr
		}

		var env struct {
			Code int             `json:"code"`
			Msg  string          `json:"msg"`
			Data json.RawMessage `json:"data"`
		}
		parsedOK := json.Unmarshal(raw, &env) == nil

		if isTokenExpiredError(resp.StatusCode, env.Code) && !refreshedToken {
			a.invalidateToken(tok)
			refreshedToken = true
			continue
		}
		if isRateLimitOrTransient(resp.StatusCode, env.Code) && transientAttempts < feishuMaxTransientRetries {
			wait := a.retryWait(resp, transientAttempts)
			transientAttempts++
			if err := sleepWithContext(ctx, wait); err != nil {
				return err
			}
			continue
		}

		if resp.StatusCode >= 400 {
			if parsedOK && env.Code != 0 {
				return &apiError{StatusCode: resp.StatusCode, Code: env.Code, Msg: env.Msg}
			}
			return &apiError{
				StatusCode: resp.StatusCode,
				Msg:        fmt.Sprintf("POST %s: %s", path, truncateErrSnippet(raw)),
			}
		}
		if !parsedOK {
			return fmt.Errorf("parse feishu upload response: %s", truncateErrSnippet(raw))
		}
		if env.Code != 0 {
			return &apiError{StatusCode: resp.StatusCode, Code: env.Code, Msg: env.Msg}
		}
		if out != nil && len(env.Data) > 0 {
			if err := json.Unmarshal(env.Data, out); err != nil {
				return fmt.Errorf("decode feishu upload data: %w", err)
			}
		}
		return nil
	}
}

// GetBotInfo fetches the bot's own open_id via /open-apis/bot/v3/info.
func (a *apiClient) GetBotInfo(ctx context.Context) (string, error) {
	raw, err := a.doJSONRaw(ctx, http.MethodGet, "/open-apis/bot/v3/info", nil)
	if err != nil {
		return "", err
	}
	var parsed struct {
		Bot struct {
			OpenID string `json:"open_id"`
		} `json:"bot"`
		Data struct {
			Bot struct {
				OpenID string `json:"open_id"`
			} `json:"bot"`
			OpenID string `json:"open_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("decode feishu bot info: %w", err)
	}
	if parsed.Bot.OpenID != "" {
		return parsed.Bot.OpenID, nil
	}
	if parsed.Data.Bot.OpenID != "" {
		return parsed.Data.Bot.OpenID, nil
	}
	return parsed.Data.OpenID, nil
}

// SendMessage sends a message to a chat_id (receive_id_type=chat_id) and returns message_id.
func (a *apiClient) SendMessage(ctx context.Context, chatID, msgType, contentJSON string) (string, error) {
	return a.SendMessageTo(ctx, "chat_id", chatID, msgType, contentJSON)
}

// SendMessageTo sends a message to an explicit Feishu receive_id (e.g. open_id, user_id,
// union_id, or chat_id) and returns the created message_id.
func (a *apiClient) SendMessageTo(ctx context.Context, receiveIDType, receiveID, msgType, contentJSON string) (string, error) {
	var data struct {
		MessageID string `json:"message_id"`
	}
	err := a.doJSON(ctx, http.MethodPost, "/open-apis/im/v1/messages?receive_id_type="+url.QueryEscape(receiveIDType), map[string]any{
		"receive_id": receiveID,
		"msg_type":   msgType,
		"content":    contentJSON,
		"uuid":       newFeishuUUID(),
	}, &data)
	return data.MessageID, err
}

// ReplyMessage replies to a specific message_id (optionally inside thread) and returns the new message_id.
func (a *apiClient) ReplyMessage(ctx context.Context, parentMsgID, msgType, contentJSON string, inThread bool) (string, error) {
	var data struct {
		MessageID string `json:"message_id"`
	}
	payload := map[string]any{
		"msg_type": msgType,
		"content":  contentJSON,
		"uuid":     newFeishuUUID(),
	}
	if inThread {
		payload["reply_in_thread"] = true
	}
	err := a.doJSON(ctx, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(parentMsgID)+"/reply", payload, &data)
	return data.MessageID, err
}

// PatchMessage updates an interactive card message in-place (fallback when CardKit is unavailable
// or to update expired/canceled approval cards).
func (a *apiClient) PatchMessage(ctx context.Context, msgID, contentJSON string) error {
	return a.doJSON(ctx, http.MethodPatch, "/open-apis/im/v1/messages/"+url.PathEscape(msgID), map[string]any{
		"content": contentJSON,
	}, nil)
}

// CreateCardKitEntity creates a CardKit v1 card entity from Card JSON 2.0 string.
func (a *apiClient) CreateCardKitEntity(ctx context.Context, cardJSON string) (string, error) {
	var data struct {
		CardID string `json:"card_id"`
	}
	err := a.doJSON(ctx, http.MethodPost, "/open-apis/cardkit/v1/cards", map[string]any{
		"type": "card_json",
		"data": cardJSON,
	}, &data)
	return data.CardID, err
}

// StreamCardElement updates a CardKit v1 markdown/text element with typewriter streaming.
func (a *apiClient) StreamCardElement(ctx context.Context, cardID, elementID, content string, seq int) error {
	path := fmt.Sprintf("/open-apis/cardkit/v1/cards/%s/elements/%s/content", url.PathEscape(cardID), url.PathEscape(elementID))
	return a.doJSON(ctx, http.MethodPut, path, map[string]any{
		"content":  content,
		"sequence": seq,
		"uuid":     newFeishuUUID(),
	}, nil)
}

// UpdateCardSettings updates CardKit v1 card settings (e.g. closing streaming_mode & summary).
func (a *apiClient) UpdateCardSettings(ctx context.Context, cardID string, settingsJSON string, seq int) error {
	path := fmt.Sprintf("/open-apis/cardkit/v1/cards/%s/settings", url.PathEscape(cardID))
	return a.doJSON(ctx, http.MethodPatch, path, map[string]any{
		"settings": settingsJSON,
		"sequence": seq,
		"uuid":     newFeishuUUID(),
	}, nil)
}

// UpdateCardFull replaces the entire CardKit v1 card entity JSON (used as Finish fallback).
func (a *apiClient) UpdateCardFull(ctx context.Context, cardID, cardJSON string, seq int) error {
	path := fmt.Sprintf("/open-apis/cardkit/v1/cards/%s", url.PathEscape(cardID))
	return a.doJSON(ctx, http.MethodPut, path, map[string]any{
		"card": map[string]string{
			"type": "card_json",
			"data": cardJSON,
		},
		"sequence": seq,
		"uuid":     newFeishuUUID(),
	}, nil)
}

// AddReaction adds an emoji reaction to messageID and returns the reaction_id.
func (a *apiClient) AddReaction(ctx context.Context, messageID, emojiType string) (string, error) {
	var data struct {
		ReactionID string `json:"reaction_id"`
	}
	err := a.doJSON(ctx, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(messageID)+"/reactions", map[string]any{
		"reaction_type": map[string]string{"emoji_type": emojiType},
	}, &data)
	return data.ReactionID, err
}

// DeleteReaction removes a reaction by reaction_id.
func (a *apiClient) DeleteReaction(ctx context.Context, messageID, reactionID string) error {
	path := fmt.Sprintf("/open-apis/im/v1/messages/%s/reactions/%s", url.PathEscape(messageID), url.PathEscape(reactionID))
	return a.doJSON(ctx, http.MethodDelete, path, nil, nil)
}

// GetMessage fetches a single message's readable text (used for quoted parent messages).
func (a *apiClient) GetMessage(ctx context.Context, messageID string) (string, error) {
	var data struct {
		Items []feishuMessageItem `json:"items"`
	}
	if err := a.doJSON(ctx, http.MethodGet, "/open-apis/im/v1/messages/"+url.PathEscape(messageID), nil, &data); err != nil {
		return "", err
	}
	if len(data.Items) == 0 {
		return "", nil
	}
	return extractFeishuMessageSummary(data.Items[0].MsgType, data.Items[0].Body.Content), nil
}

type feishuMessageItem struct {
	MessageID  string `json:"message_id"`
	MsgType    string `json:"msg_type"`
	CreateTime string `json:"create_time"`
	Sender     struct {
		ID         string `json:"id"`
		SenderType string `json:"sender_type"`
	} `json:"sender"`
	Body struct {
		Content string `json:"content"`
	} `json:"body"`
}

// ListHistory fetches recent messages from a chat or thread.
func (a *apiClient) ListHistory(ctx context.Context, containerType, containerID string, limit int) ([]channel.HistoryMessage, error) {
	q := url.Values{}
	q.Set("container_id_type", containerType)
	q.Set("container_id", containerID)
	q.Set("page_size", strconv.Itoa(limit))
	q.Set("sort_type", "ByCreateTimeDesc")

	var data struct {
		Items []feishuMessageItem `json:"items"`
	}
	if err := a.doJSON(ctx, http.MethodGet, "/open-apis/im/v1/messages?"+q.Encode(), nil, &data); err != nil {
		return nil, err
	}
	// Reverse to chronological order (oldest -> newest).
	out := make([]channel.HistoryMessage, 0, len(data.Items))
	for i := len(data.Items) - 1; i >= 0; i-- {
		it := data.Items[i]
		ts := it.CreateTime
		if ms, err := strconv.ParseInt(it.CreateTime, 10, 64); err == nil && ms > 0 {
			ts = time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05")
		}
		txt := extractFeishuMessageSummary(it.MsgType, it.Body.Content)
		if txt == "" {
			txt = "[" + it.MsgType + "]"
		}
		out = append(out, channel.HistoryMessage{
			MessageID: it.MessageID,
			Sender:    it.Sender.ID,
			Timestamp: ts,
			Text:      txt,
		})
	}
	return out, nil
}

type chatMember struct {
	MemberID string `json:"member_id"`
	Name     string `json:"name"`
}

// ListChatMembers lists members in a group chat (up to limit).
func (a *apiClient) ListChatMembers(ctx context.Context, chatID string, limit int) ([]chatMember, error) {
	q := url.Values{}
	q.Set("member_id_type", "open_id")
	q.Set("page_size", strconv.Itoa(limit))

	var data struct {
		Items []chatMember `json:"items"`
	}
	err := a.doJSON(ctx, http.MethodGet, "/open-apis/im/v1/chats/"+url.PathEscape(chatID)+"/members?"+q.Encode(), nil, &data)
	return data.Items, err
}

// DownloadResource downloads an inbound message image or file attachment with token-expiry
// and rate-limit retries and a strict MaxAssetBytes cap.
func (a *apiClient) DownloadResource(ctx context.Context, messageID, fileKey, resType string) ([]byte, string, error) {
	u := fmt.Sprintf("%s/open-apis/im/v1/messages/%s/resources/%s?type=%s",
		a.baseURL, url.PathEscape(messageID), url.PathEscape(fileKey), url.QueryEscape(resType))

	refreshedToken := false
	transientAttempts := 0
	for {
		tok, err := a.getTenantToken(ctx)
		if err != nil {
			return nil, "", err
		}
		reqCtx, cancel := a.requestContext(ctx)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
		if err != nil {
			cancel()
			return nil, "", err
		}
		req.Header.Set("Authorization", "Bearer "+tok)

		resp, err := a.httpClient.Do(req)
		if err != nil {
			cancel()
			return nil, "", err
		}

		if resp.StatusCode != http.StatusOK {
			errRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()

			var ae struct {
				Code int    `json:"code"`
				Msg  string `json:"msg"`
			}
			_ = json.Unmarshal(errRaw, &ae)

			if isTokenExpiredError(resp.StatusCode, ae.Code) && !refreshedToken {
				a.invalidateToken(tok)
				refreshedToken = true
				continue
			}
			if isRateLimitOrTransient(resp.StatusCode, ae.Code) && transientAttempts < feishuMaxTransientRetries {
				wait := a.retryWait(resp, transientAttempts)
				transientAttempts++
				if err := sleepWithContext(ctx, wait); err != nil {
					return nil, "", err
				}
				continue
			}
			if ae.Code != 0 {
				return nil, "", &apiError{StatusCode: resp.StatusCode, Code: ae.Code, Msg: ae.Msg}
			}
			return nil, "", fmt.Errorf("feishu download HTTP %d: %s", resp.StatusCode, truncateErrSnippet(errRaw))
		}

		data, rerr := io.ReadAll(io.LimitReader(resp.Body, session.MaxAssetBytes+1))
		ct := resp.Header.Get("Content-Type")
		_ = resp.Body.Close()
		cancel()
		if rerr != nil {
			return nil, "", rerr
		}
		if len(data) > session.MaxAssetBytes {
			return nil, "", fmt.Errorf("feishu resource exceeds max size (%d bytes)", session.MaxAssetBytes)
		}
		return data, ct, nil
	}
}

// UploadImage uploads an image and returns Feishu's image_key.
func (a *apiClient) UploadImage(ctx context.Context, filename string, data []byte) (string, error) {
	if len(data) > feishuMaxImageUploadBytes {
		return "", fmt.Errorf("feishu image %q (%d bytes) exceeds 10 MiB upload limit", filename, len(data))
	}
	var out struct {
		ImageKey string `json:"image_key"`
	}
	err := a.doMultipart(ctx, "/open-apis/im/v1/images", map[string]string{
		"image_type": "message",
	}, "image", filename, data, &out)
	if err != nil {
		return "", err
	}
	if out.ImageKey == "" {
		return "", &apiError{Msg: "empty image_key in response"}
	}
	return out.ImageKey, nil
}

// UploadFile uploads a file and returns Feishu's file_key.
func (a *apiClient) UploadFile(ctx context.Context, filename string, data []byte) (string, error) {
	if len(data) > feishuMaxFileUploadBytes {
		return "", fmt.Errorf("feishu file %q (%d bytes) exceeds 30 MiB upload limit", filename, len(data))
	}
	var out struct {
		FileKey string `json:"file_key"`
	}
	err := a.doMultipart(ctx, "/open-apis/im/v1/files", map[string]string{
		"file_type": feishuFileType(filename),
		"file_name": filename,
	}, "file", filename, data, &out)
	if err != nil {
		return "", err
	}
	if out.FileKey == "" {
		return "", &apiError{Msg: "empty file_key in response"}
	}
	return out.FileKey, nil
}

func feishuFileType(filename string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".opus":
		return "opus"
	case ".mp4":
		return "mp4"
	case ".pdf":
		return "pdf"
	case ".doc", ".docx":
		return "doc"
	case ".xls", ".xlsx":
		return "xls"
	case ".ppt", ".pptx":
		return "ppt"
	default:
		return "stream"
	}
}

func newFeishuUUID() string {
	var b [16]byte
	_, _ = cryptorand.Read(b[:])
	return "weft_" + hex.EncodeToString(b[:])
}
