package wecom

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yankeguo/weft/internal/session"
)

const maxWeComMessageBytes = 2000

// apiClient is a zero-dependency REST client for WeCom self-built app APIs.
type apiClient struct {
	baseURL    string
	corpID     string
	corpSecret string
	agentID    int64
	httpClient *http.Client

	tokMu      sync.Mutex
	token      string
	tokenUntil time.Time
}

func newAPIClient(baseURL, corpID, corpSecret string, agentID int64, httpClient *http.Client) *apiClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &apiClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		corpID:     corpID,
		corpSecret: corpSecret,
		agentID:    agentID,
		httpClient: httpClient,
	}
}

func (a *apiClient) getToken(ctx context.Context) (string, error) {
	a.tokMu.Lock()
	defer a.tokMu.Unlock()
	if a.token != "" && time.Now().Before(a.tokenUntil) {
		return a.token, nil
	}
	u := fmt.Sprintf("%s/cgi-bin/gettoken?corpid=%s&corpsecret=%s",
		a.baseURL, url.QueryEscape(a.corpID), url.QueryEscape(a.corpSecret))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("wecom gettoken: %w", err)
	}
	defer resp.Body.Close()

	var parsed struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return "", fmt.Errorf("parse wecom gettoken: %w", err)
	}
	if parsed.ErrCode != 0 || parsed.AccessToken == "" {
		return "", fmt.Errorf("wecom gettoken error %d: %s", parsed.ErrCode, parsed.ErrMsg)
	}
	ttl := time.Duration(parsed.ExpiresIn)*time.Second - 5*time.Minute
	if ttl < time.Minute {
		ttl = time.Minute
	}
	a.token = parsed.AccessToken
	a.tokenUntil = time.Now().Add(ttl)
	return a.token, nil
}

func (a *apiClient) postJSON(ctx context.Context, endpoint string, payload any, out any) error {
	tok, err := a.getToken(ctx)
	if err != nil {
		return err
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	u := fmt.Sprintf("%s%s%saccess_token=%s", a.baseURL, endpoint, sep, url.QueryEscape(tok))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("wecom HTTP %d on %s: %s", resp.StatusCode, endpoint, string(raw))
	}
	var env struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("parse wecom response: %w", err)
	}
	if env.ErrCode != 0 {
		return fmt.Errorf("wecom api error %d: %s", env.ErrCode, env.ErrMsg)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode wecom response: %w", err)
		}
	}
	return nil
}

// SendText sends plain text to toUser, automatically splitting messages over 2000 UTF-8 bytes.
func (a *apiClient) SendText(ctx context.Context, toUser, content string) error {
	for _, chunk := range splitUTF8Chunks(content, maxWeComMessageBytes) {
		err := a.postJSON(ctx, "/cgi-bin/message/send", map[string]any{
			"touser":  toUser,
			"msgtype": "text",
			"agentid": a.agentID,
			"text":    map[string]string{"content": chunk},
		}, nil)
		if err != nil {
			return err
		}
	}
	return nil
}

// SendMarkdown sends markdown text to toUser, splitting safely at UTF-8 & line boundaries.
func (a *apiClient) SendMarkdown(ctx context.Context, toUser, content string) error {
	for _, chunk := range splitUTF8Chunks(content, maxWeComMessageBytes) {
		err := a.postJSON(ctx, "/cgi-bin/message/send", map[string]any{
			"touser":   toUser,
			"msgtype":  "markdown",
			"agentid":  a.agentID,
			"markdown": map[string]string{"content": chunk},
		}, nil)
		if err != nil {
			return err
		}
	}
	return nil
}

// SendImage sends a previously uploaded media_id as an image message.
func (a *apiClient) SendImage(ctx context.Context, toUser, mediaID string) error {
	return a.postJSON(ctx, "/cgi-bin/message/send", map[string]any{
		"touser":  toUser,
		"msgtype": "image",
		"agentid": a.agentID,
		"image":   map[string]string{"media_id": mediaID},
	}, nil)
}

// SendFile sends a previously uploaded media_id as a file message.
func (a *apiClient) SendFile(ctx context.Context, toUser, mediaID string) error {
	return a.postJSON(ctx, "/cgi-bin/message/send", map[string]any{
		"touser":  toUser,
		"msgtype": "file",
		"agentid": a.agentID,
		"file":    map[string]string{"media_id": mediaID},
	}, nil)
}

// SendTemplateCard sends a WeCom template_card (text_notice, button_interaction, etc.).
func (a *apiClient) SendTemplateCard(ctx context.Context, toUser string, card map[string]any) (string, error) {
	var resp struct {
		ResponseCode string `json:"response_code"`
	}
	err := a.postJSON(ctx, "/cgi-bin/message/send", map[string]any{
		"touser":        toUser,
		"msgtype":       "template_card",
		"agentid":       a.agentID,
		"template_card": card,
	}, &resp)
	return resp.ResponseCode, err
}

// UpdateTemplateCard disables a button_interaction card and replaces its button label.
func (a *apiClient) UpdateTemplateCard(ctx context.Context, toUser, responseCode, replaceName string) error {
	return a.postJSON(ctx, "/cgi-bin/message/update_template_card", map[string]any{
		"userids":       []string{toUser},
		"agentid":       a.agentID,
		"response_code": responseCode,
		"button": map[string]string{
			"replace_name": replaceName,
		},
	}, nil)
}

// UploadMedia uploads temporary media (type: "image" | "file") and returns media_id.
func (a *apiClient) UploadMedia(ctx context.Context, mediaType, filename string, data []byte) (string, error) {
	tok, err := a.getToken(ctx)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("media", filename)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(data); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	u := fmt.Sprintf("%s/cgi-bin/media/upload?access_token=%s&type=%s",
		a.baseURL, url.QueryEscape(tok), url.QueryEscape(mediaType))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var parsed struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		MediaID string `json:"media_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return "", err
	}
	if parsed.ErrCode != 0 || parsed.MediaID == "" {
		return "", fmt.Errorf("wecom media/upload error %d: %s", parsed.ErrCode, parsed.ErrMsg)
	}
	return parsed.MediaID, nil
}

// DownloadMedia downloads an inbound temporary media attachment by media_id.
func (a *apiClient) DownloadMedia(ctx context.Context, mediaID string) (data []byte, filename, mimeType string, err error) {
	tok, err := a.getToken(ctx)
	if err != nil {
		return nil, "", "", err
	}
	u := fmt.Sprintf("%s/cgi-bin/media/get?access_token=%s&media_id=%s",
		a.baseURL, url.QueryEscape(tok), url.QueryEscape(mediaID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", "", err
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", fmt.Errorf("wecom media/get HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, session.MaxAssetBytes+1))
	if err != nil {
		return nil, "", "", err
	}
	if len(raw) > session.MaxAssetBytes {
		return nil, "", "", fmt.Errorf("wecom media exceeds max size (%d bytes)", session.MaxAssetBytes)
	}
	// Check if WeCom returned a JSON error payload instead of binary media.
	if strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		var apiErr struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
		}
		if json.Unmarshal(raw, &apiErr) == nil && apiErr.ErrCode != 0 {
			return nil, "", "", fmt.Errorf("wecom media/get error %d: %s", apiErr.ErrCode, apiErr.ErrMsg)
		}
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, perr := mime.ParseMediaType(cd); perr == nil {
			filename = params["filename"]
		}
	}
	return raw, filename, resp.Header.Get("Content-Type"), nil
}

// splitUTF8Chunks splits s into valid UTF-8 chunks each <= maxBytes, preferring newline boundaries.
func splitUTF8Chunks(s string, maxBytes int) []string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return []string{s}
	}
	var chunks []string
	rem := s
	for len(rem) > maxBytes {
		cut := maxBytes
		// Prefer breaking on a newline in the second half of the window.
		if nl := strings.LastIndexByte(rem[:cut], '\n'); nl > maxBytes/2 {
			cut = nl + 1
		} else {
			for cut > 0 && !utf8.RuneStart(rem[cut]) {
				cut--
			}
			if cut == 0 {
				_, size := utf8.DecodeRuneInString(rem)
				cut = size
			}
		}
		chunks = append(chunks, strings.TrimRight(rem[:cut], "\n"))
		rem = strings.TrimLeft(rem[cut:], "\n")
	}
	if rem != "" {
		chunks = append(chunks, rem)
	}
	return chunks
}
