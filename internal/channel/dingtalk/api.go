package dingtalk

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/session"
)

const (
	topicBotMessage   = "/v1.0/im/bot/messages/get"
	topicCardCallback = "/v1.0/card/instances/callback"

	maxUploadMediaBytes = 20 * 1024 * 1024 // DingTalk media/upload max 20 MiB
	maxOTOBatchUsers    = 20               // DingTalk oToMessages/batchSend max 20 userIds per call
	maxAPIResponseBytes = 4 * 1024 * 1024
)

type apiClient struct {
	apiURL       string // e.g. https://api.dingtalk.com
	oapiURL      string // e.g. https://oapi.dingtalk.com
	clientID     string
	clientSecret string
	robotCode    string
	httpClient   *http.Client

	v1Mu      sync.Mutex
	v1Token   string
	v1Expires time.Time

	oapiMu      sync.Mutex
	oapiToken   string
	oapiExpires time.Time
}

func newAPIClient(cfg *config.ChannelConfig, httpClient *http.Client) *apiClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &apiClient{
		apiURL:       cfg.EffectiveDingTalkAPIURL(),
		oapiURL:      cfg.EffectiveDingTalkOAPIURL(),
		clientID:     strings.TrimSpace(cfg.ClientID),
		clientSecret: strings.TrimSpace(cfg.ClientSecret),
		robotCode:    cfg.EffectiveDingTalkRobotCode(),
		httpClient:   httpClient,
	}
}

func (a *apiClient) requireHTTPS() bool {
	return strings.HasPrefix(strings.ToLower(a.apiURL), "https://")
}

func (a *apiClient) validateExternalURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return errors.New("invalid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if a.requireHTTPS() {
		if scheme != "https" {
			return fmt.Errorf("URL scheme %q rejected (https required)", u.Scheme)
		}
		return nil
	}
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("URL scheme %q rejected (http/https required)", u.Scheme)
	}
	return nil
}

func (a *apiClient) validateWSURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return errors.New("invalid WebSocket endpoint URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if a.requireHTTPS() {
		if scheme != "wss" {
			return fmt.Errorf("WebSocket scheme %q rejected (wss required)", u.Scheme)
		}
		return nil
	}
	if scheme != "ws" && scheme != "wss" {
		return fmt.Errorf("WebSocket scheme %q rejected (ws/wss required)", u.Scheme)
	}
	return nil
}

func (a *apiClient) safeRedirectClient() *http.Client {
	cp := *a.httpClient
	oldCheck := cp.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("stopped after 5 redirects")
		}
		if err := a.validateExternalURL(req.URL.String()); err != nil {
			return err
		}
		if oldCheck != nil {
			return oldCheck(req, via)
		}
		return nil
	}
	return &cp
}

// --- Access Tokens ---

func (a *apiClient) getV1Token(ctx context.Context, forceRefresh bool) (string, error) {
	a.v1Mu.Lock()
	defer a.v1Mu.Unlock()

	if !forceRefresh && a.v1Token != "" && time.Now().Before(a.v1Expires) {
		return a.v1Token, nil
	}
	body, err := json.Marshal(map[string]string{
		"appKey":    a.clientID,
		"appSecret": a.clientSecret,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.apiURL+"/v1.0/oauth2/accessToken", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("dingtalk v1 accessToken request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return "", fmt.Errorf("read dingtalk v1 accessToken response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("dingtalk v1 accessToken HTTP %d: %s", resp.StatusCode, parseV1Err(raw))
	}
	var out struct {
		AccessToken string `json:"accessToken"`
		ExpireIn    int64  `json:"expireIn"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode dingtalk v1 accessToken response: %w", err)
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return "", errors.New("dingtalk v1 accessToken returned empty token")
	}
	ttl := time.Duration(out.ExpireIn) * time.Second
	if ttl <= 0 {
		ttl = 7200 * time.Second
	}
	margin := 5 * time.Minute
	if ttl <= 2*margin {
		margin = ttl / 4
	}
	a.v1Token = out.AccessToken
	a.v1Expires = time.Now().Add(ttl - margin)
	return a.v1Token, nil
}

func (a *apiClient) invalidateV1Token(stale string) {
	a.v1Mu.Lock()
	if a.v1Token == stale {
		a.v1Token = ""
		a.v1Expires = time.Time{}
	}
	a.v1Mu.Unlock()
}

func (a *apiClient) getOAPIToken(ctx context.Context, forceRefresh bool) (string, error) {
	a.oapiMu.Lock()
	defer a.oapiMu.Unlock()

	if !forceRefresh && a.oapiToken != "" && time.Now().Before(a.oapiExpires) {
		return a.oapiToken, nil
	}
	q := url.Values{}
	q.Set("appkey", a.clientID)
	q.Set("appsecret", a.clientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.oapiURL+"/gettoken?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("dingtalk oapi gettoken request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return "", fmt.Errorf("read dingtalk oapi gettoken response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("dingtalk oapi gettoken HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode dingtalk oapi gettoken response: %w", err)
	}
	if out.ErrCode != 0 {
		return "", fmt.Errorf("dingtalk oapi gettoken error (%d): %s", out.ErrCode, out.ErrMsg)
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return "", errors.New("dingtalk oapi gettoken returned empty token")
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 7200 * time.Second
	}
	margin := 5 * time.Minute
	if ttl <= 2*margin {
		margin = ttl / 4
	}
	a.oapiToken = out.AccessToken
	a.oapiExpires = time.Now().Add(ttl - margin)
	return a.oapiToken, nil
}

func (a *apiClient) invalidateOAPIToken(stale string) {
	a.oapiMu.Lock()
	if a.oapiToken == stale {
		a.oapiToken = ""
		a.oapiExpires = time.Time{}
	}
	a.oapiMu.Unlock()
}

type v1APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *v1APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("dingtalk API HTTP %d (%s): %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("dingtalk API HTTP %d: %s", e.Status, e.Message)
}

func (e *v1APIError) isAuthError() bool {
	if e.Status == http.StatusUnauthorized {
		return true
	}
	code := strings.ToLower(strings.TrimSpace(e.Code))
	return strings.Contains(code, "invalidauthentication") ||
		strings.Contains(code, "invalidaccesstoken") ||
		strings.Contains(code, "tokenexpired")
}

func parseV1Err(raw []byte) string {
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil && (e.Code != "" || e.Message != "") {
		if e.Code != "" {
			return fmt.Sprintf("%s: %s", e.Code, e.Message)
		}
		return e.Message
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

func (a *apiClient) doV1JSON(ctx context.Context, method, path string, payload any, out any) error {
	var bodyBytes []byte
	if payload != nil {
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}

	for attempt := range 2 {
		tok, err := a.getV1Token(ctx, attempt > 0)
		if err != nil {
			return err
		}
		var reader io.Reader
		if bodyBytes != nil {
			reader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, a.apiURL+path, reader)
		if err != nil {
			return err
		}
		req.Header.Set("x-acs-dingtalk-access-token", tok)
		req.Header.Set("Accept", "application/json")
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := a.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("dingtalk %s %s: %w", method, path, err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read dingtalk %s %s: %w", method, path, readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			apiErr := &v1APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
			var parsed struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if json.Unmarshal(raw, &parsed) == nil && (parsed.Code != "" || parsed.Message != "") {
				apiErr.Code = parsed.Code
				apiErr.Message = parsed.Message
			}
			if attempt == 0 && apiErr.isAuthError() {
				a.invalidateV1Token(tok)
				continue
			}
			return apiErr
		}
		if out != nil && len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("decode dingtalk %s %s: %w", method, path, err)
			}
		}
		return nil
	}
	return errors.New("dingtalk API request failed after retry")
}

// --- Stream Gateway Registration ---

type streamConnectionInfo struct {
	Endpoint string `json:"endpoint"`
	Ticket   string `json:"ticket"`
}

func (a *apiClient) OpenConnection(ctx context.Context) (streamConnectionInfo, error) {
	payload := map[string]any{
		"clientId":     a.clientID,
		"clientSecret": a.clientSecret,
		"subscriptions": []map[string]string{
			{"type": "CALLBACK", "topic": topicBotMessage},
			{"type": "CALLBACK", "topic": topicCardCallback},
		},
		"ua": "weft-dingtalk-stream/1.0",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return streamConnectionInfo{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.apiURL+"/v1.0/gateway/connections/open", bytes.NewReader(body))
	if err != nil {
		return streamConnectionInfo{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return streamConnectionInfo{}, fmt.Errorf("dingtalk open stream connection: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return streamConnectionInfo{}, fmt.Errorf("read dingtalk open stream response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return streamConnectionInfo{}, fmt.Errorf("dingtalk open stream HTTP %d: %s", resp.StatusCode, parseV1Err(raw))
	}
	var info streamConnectionInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return streamConnectionInfo{}, fmt.Errorf("decode dingtalk open stream response: %w", err)
	}
	if strings.TrimSpace(info.Endpoint) == "" || strings.TrimSpace(info.Ticket) == "" {
		return streamConnectionInfo{}, errors.New("dingtalk open stream returned empty endpoint or ticket")
	}
	if err := a.validateWSURL(info.Endpoint); err != nil {
		return streamConnectionInfo{}, fmt.Errorf("dingtalk open stream returned invalid endpoint: %w", err)
	}
	return info, nil
}

// --- SessionWebhook & OpenAPI Messaging ---

func (a *apiClient) SendSessionWebhook(ctx context.Context, webhookURL string, payload any) error {
	if err := a.validateExternalURL(webhookURL); err != nil {
		return fmt.Errorf("invalid sessionWebhook: %w", err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(webhookURL), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := a.safeRedirectClient().Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk sessionWebhook send: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return fmt.Errorf("read dingtalk sessionWebhook response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("dingtalk sessionWebhook HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &res) == nil && res.ErrCode != 0 {
		return fmt.Errorf("dingtalk sessionWebhook error (%d): %s", res.ErrCode, res.ErrMsg)
	}
	return nil
}

func (a *apiClient) SendOTO(ctx context.Context, userIDs []string, msgKey string, msgParam any) error {
	if len(userIDs) == 0 {
		return errors.New("userIDs is empty")
	}
	paramJSON, err := json.Marshal(msgParam)
	if err != nil {
		return err
	}
	for start := 0; start < len(userIDs); start += maxOTOBatchUsers {
		end := min(start+maxOTOBatchUsers, len(userIDs))
		payload := map[string]any{
			"robotCode": a.robotCode,
			"userIds":   userIDs[start:end],
			"msgKey":    msgKey,
			"msgParam":  string(paramJSON),
		}
		if err := a.doV1JSON(ctx, http.MethodPost, "/v1.0/robot/oToMessages/batchSend", payload, nil); err != nil {
			return err
		}
	}
	return nil
}

func (a *apiClient) SendGroup(ctx context.Context, openConversationID, msgKey string, msgParam any) error {
	if strings.TrimSpace(openConversationID) == "" {
		return errors.New("openConversationId is empty")
	}
	paramJSON, err := json.Marshal(msgParam)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"robotCode":          a.robotCode,
		"openConversationId": openConversationID,
		"msgKey":             msgKey,
		"msgParam":           string(paramJSON),
	}
	return a.doV1JSON(ctx, http.MethodPost, "/v1.0/robot/groupMessages/send", payload, nil)
}

// --- Media Download & Upload ---

func (a *apiClient) DownloadMessageFile(ctx context.Context, downloadCode, robotCode string) ([]byte, string, error) {
	if strings.TrimSpace(downloadCode) == "" {
		return nil, "", errors.New("empty downloadCode")
	}
	rc := strings.TrimSpace(robotCode)
	if rc == "" {
		rc = a.robotCode
	}
	var res struct {
		DownloadURL string `json:"downloadUrl"`
	}
	err := a.doV1JSON(ctx, http.MethodPost, "/v1.0/robot/messageFiles/download", map[string]string{
		"robotCode":    rc,
		"downloadCode": downloadCode,
	}, &res)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(res.DownloadURL) == "" {
		return nil, "", errors.New("dingtalk messageFiles/download returned empty downloadUrl")
	}
	if err := a.validateExternalURL(res.DownloadURL); err != nil {
		return nil, "", fmt.Errorf("invalid downloadUrl: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, res.DownloadURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := a.safeRedirectClient().Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("download dingtalk media: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("download dingtalk media HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(session.MaxAssetBytes)+1))
	if err != nil {
		return nil, "", fmt.Errorf("read dingtalk media: %w", err)
	}
	if len(data) == 0 {
		return nil, "", errors.New("downloaded media is empty")
	}
	if len(data) > session.MaxAssetBytes {
		return nil, "", fmt.Errorf("media exceeds max size (%d bytes)", session.MaxAssetBytes)
	}
	return data, resp.Header.Get("Content-Disposition"), nil
}

func isOAPITokenExpired(errCode int) bool {
	switch errCode {
	case 40001, 40014, 41001, 42001:
		return true
	default:
		return false
	}
}

func (a *apiClient) UploadMedia(ctx context.Context, mediaType, filename string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("empty media payload")
	}
	if len(data) > maxUploadMediaBytes {
		return "", fmt.Errorf("media exceeds DingTalk 20 MiB upload limit (%d bytes)", len(data))
	}
	if strings.TrimSpace(filename) == "" {
		filename = "file.bin"
	}

	for attempt := range 2 {
		tok, err := a.getOAPIToken(ctx, attempt > 0)
		if err != nil {
			return "", err
		}

		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("media", filename)
		if err != nil {
			return "", err
		}
		if _, err := part.Write(data); err != nil {
			return "", err
		}
		if err := mw.Close(); err != nil {
			return "", err
		}

		q := url.Values{}
		q.Set("access_token", tok)
		q.Set("type", mediaType)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.oapiURL+"/media/upload?"+q.Encode(), &body)
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())

		resp, err := a.httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("dingtalk media upload: %w", err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		resp.Body.Close()
		if readErr != nil {
			return "", fmt.Errorf("read dingtalk media upload response: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("dingtalk media upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var out struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
			MediaID string `json:"media_id"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", fmt.Errorf("decode dingtalk media upload response: %w", err)
		}
		if out.ErrCode != 0 {
			if attempt == 0 && isOAPITokenExpired(out.ErrCode) {
				a.invalidateOAPIToken(tok)
				continue
			}
			return "", fmt.Errorf("dingtalk media upload error (%d): %s", out.ErrCode, out.ErrMsg)
		}
		if strings.TrimSpace(out.MediaID) == "" {
			return "", errors.New("dingtalk media upload returned empty media_id")
		}
		return out.MediaID, nil
	}
	return "", errors.New("dingtalk media upload failed after retry")
}

// --- Interactive & AI Cards ---

type cardCreateDeliverRequest struct {
	CardTemplateID     string
	OutTrackID         string
	IsGroup            bool
	TargetID           string // openConversationId for group; userId (staffId) for DM
	CardParamMap       map[string]string
	LastMessageSummary string
}

func (a *apiClient) CreateAndDeliverCard(ctx context.Context, req cardCreateDeliverRequest) error {
	if strings.TrimSpace(req.CardTemplateID) == "" {
		return errors.New("cardTemplateId is required")
	}
	if strings.TrimSpace(req.OutTrackID) == "" {
		return errors.New("outTrackId is required")
	}
	if strings.TrimSpace(req.TargetID) == "" {
		return errors.New("targetId is required")
	}
	summary := strings.TrimSpace(req.LastMessageSummary)
	if summary == "" {
		summary = "AI 助手消息"
	}
	payload := map[string]any{
		"cardTemplateId": req.CardTemplateID,
		"outTrackId":     req.OutTrackID,
		"callbackType":   "STREAM",
		"userIdType":     1,
		"cardData": map[string]any{
			"cardParamMap": req.CardParamMap,
		},
	}
	if req.IsGroup {
		payload["openSpaceId"] = "dtv1.card//IM_GROUP." + req.TargetID
		payload["imGroupOpenSpaceModel"] = map[string]any{
			"supportForward": true,
			"lastMessageI18n": map[string]string{
				"ZH_CN": summary,
			},
		}
		payload["imGroupOpenDeliverModel"] = map[string]any{
			"robotCode": a.robotCode,
		}
	} else {
		payload["openSpaceId"] = "dtv1.card//IM_ROBOT." + req.TargetID
		payload["imRobotOpenSpaceModel"] = map[string]any{
			"supportForward": true,
			"lastMessageI18n": map[string]string{
				"ZH_CN": summary,
			},
		}
		payload["imRobotOpenDeliverModel"] = map[string]any{
			"spaceType": "IM_ROBOT",
		}
	}
	return a.doV1JSON(ctx, http.MethodPost, "/v1.0/card/instances/createAndDeliver", payload, nil)
}

func (a *apiClient) StreamCard(ctx context.Context, outTrackID, key, content string, isFull, isFinalize, isError bool) error {
	payload := map[string]any{
		"outTrackId": outTrackID,
		"guid":       generateID("guid"),
		"key":        key,
		"content":    content,
		"isFull":     isFull,
		"isFinalize": isFinalize,
		"isError":    isError,
	}
	return a.doV1JSON(ctx, http.MethodPut, "/v1.0/card/streaming", payload, nil)
}

func (a *apiClient) UpdateCard(ctx context.Context, outTrackID string, cardParamMap map[string]string) error {
	payload := map[string]any{
		"outTrackId": outTrackID,
		"userIdType": 1,
		"cardData": map[string]any{
			"cardParamMap": cardParamMap,
		},
		"cardUpdateOptions": map[string]any{
			"updateCardDataByKey": true,
		},
	}
	return a.doV1JSON(ctx, http.MethodPut, "/v1.0/card/instances", payload, nil)
}

func generateID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}
