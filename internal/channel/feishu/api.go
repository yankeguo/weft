package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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

// apiClient is a lightweight zero-SDK REST client for Feishu/Lark Open APIs.
type apiClient struct {
	baseURL    string
	appID      string
	appSecret  string
	httpClient *http.Client

	tokMu      sync.Mutex
	token      string
	tokenUntil time.Time
}

func newAPIClient(baseURL, appID, appSecret string, httpClient *http.Client) *apiClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &apiClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		appID:      appID,
		appSecret:  appSecret,
		httpClient: httpClient,
	}
}

func (a *apiClient) getTenantToken(ctx context.Context) (string, error) {
	a.tokMu.Lock()
	defer a.tokMu.Unlock()
	if a.token != "" && time.Now().Before(a.tokenUntil) {
		return a.token, nil
	}

	body, _ := json.Marshal(map[string]string{
		"app_id":     a.appID,
		"app_secret": a.appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("feishu auth: %w", err)
	}
	defer resp.Body.Close()

	var parsed struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int    `json:"expire"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return "", fmt.Errorf("parse feishu auth response: %w", err)
	}
	if parsed.Code != 0 || parsed.TenantAccessToken == "" {
		return "", fmt.Errorf("feishu auth failed (code=%d): %s", parsed.Code, parsed.Msg)
	}
	ttl := time.Duration(parsed.Expire)*time.Second - 5*time.Minute
	if ttl < time.Minute {
		ttl = time.Minute
	}
	a.token = parsed.TenantAccessToken
	a.tokenUntil = time.Now().Add(ttl)
	return a.token, nil
}

type apiError struct {
	Code int
	Msg  string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("feishu api error %d: %s", e.Code, e.Msg)
}

func (a *apiClient) doJSON(ctx context.Context, method, path string, payload any, out any) error {
	tok, err := a.getTenantToken(ctx)
	if err != nil {
		return err
	}
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var ae struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if json.Unmarshal(raw, &ae) == nil && ae.Code != 0 {
			return &apiError{Code: ae.Code, Msg: ae.Msg}
		}
		return fmt.Errorf("feishu HTTP %d on %s %s: %s", resp.StatusCode, method, path, string(raw))
	}
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("parse feishu response: %w", err)
	}
	if env.Code != 0 {
		return &apiError{Code: env.Code, Msg: env.Msg}
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decode feishu data: %w", err)
		}
	}
	return nil
}

// SendMessage sends a message to a chat_id (receive_id_type=chat_id) and returns message_id.
func (a *apiClient) SendMessage(ctx context.Context, chatID, msgType, contentJSON string) (string, error) {
	var data struct {
		MessageID string `json:"message_id"`
	}
	err := a.doJSON(ctx, http.MethodPost, "/open-apis/im/v1/messages?receive_id_type=chat_id", map[string]any{
		"receive_id": chatID,
		"msg_type":   msgType,
		"content":    contentJSON,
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
	}
	if inThread {
		payload["reply_in_thread"] = true
	}
	err := a.doJSON(ctx, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(parentMsgID)+"/reply", payload, &data)
	return data.MessageID, err
}

// PatchMessage updates an interactive card message in-place (fallback when CardKit is unavailable).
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
	}, nil)
}

// UpdateCardSettings updates CardKit v1 card settings (e.g. closing streaming_mode).
func (a *apiClient) UpdateCardSettings(ctx context.Context, cardID string, settingsJSON string, seq int) error {
	path := fmt.Sprintf("/open-apis/cardkit/v1/cards/%s/settings", url.PathEscape(cardID))
	return a.doJSON(ctx, http.MethodPatch, path, map[string]any{
		"settings": settingsJSON,
		"sequence": seq,
	}, nil)
}

// UpdateCardFull replaces the entire CardKit v1 card entity JSON.
func (a *apiClient) UpdateCardFull(ctx context.Context, cardID, cardJSON string, seq int) error {
	path := fmt.Sprintf("/open-apis/cardkit/v1/cards/%s", url.PathEscape(cardID))
	return a.doJSON(ctx, http.MethodPut, path, map[string]any{
		"card": map[string]string{
			"type": "card_json",
			"data": cardJSON,
		},
		"sequence": seq,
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
	return extractFeishuMessageText(data.Items[0].MsgType, data.Items[0].Body.Content), nil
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
		txt := extractFeishuMessageText(it.MsgType, it.Body.Content)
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

// DownloadResource downloads an inbound message image or file attachment.
func (a *apiClient) DownloadResource(ctx context.Context, messageID, fileKey, resType string) ([]byte, string, error) {
	tok, err := a.getTenantToken(ctx)
	if err != nil {
		return nil, "", err
	}
	u := fmt.Sprintf("%s/open-apis/im/v1/messages/%s/resources/%s?type=%s",
		a.baseURL, url.PathEscape(messageID), url.PathEscape(fileKey), url.QueryEscape(resType))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, "", fmt.Errorf("feishu download HTTP %d: %s", resp.StatusCode, string(b))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, session.MaxAssetBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > session.MaxAssetBytes {
		return nil, "", fmt.Errorf("feishu resource exceeds max size (%d bytes)", session.MaxAssetBytes)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// UploadImage uploads an image and returns Feishu's image_key.
func (a *apiClient) UploadImage(ctx context.Context, filename string, data []byte) (string, error) {
	tok, err := a.getTenantToken(ctx)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("image_type", "message")
	fw, err := mw.CreateFormFile("image", filename)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(data); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/open-apis/im/v1/images", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			ImageKey string `json:"image_key"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env); err != nil {
		return "", err
	}
	if env.Code != 0 || env.Data.ImageKey == "" {
		return "", &apiError{Code: env.Code, Msg: env.Msg}
	}
	return env.Data.ImageKey, nil
}

// UploadFile uploads a file and returns Feishu's file_key.
func (a *apiClient) UploadFile(ctx context.Context, filename string, data []byte) (string, error) {
	tok, err := a.getTenantToken(ctx)
	if err != nil {
		return "", err
	}
	fileType := feishuFileType(filename)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("file_type", fileType)
	_ = mw.WriteField("file_name", filename)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(data); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/open-apis/im/v1/files", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			FileKey string `json:"file_key"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env); err != nil {
		return "", err
	}
	if env.Code != 0 || env.Data.FileKey == "" {
		return "", &apiError{Code: env.Code, Msg: env.Msg}
	}
	return env.Data.FileKey, nil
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
