package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

// WeCom group @mentions commonly terminate with U+2005 (four-per-em space), which allows
// bot display names containing ASCII spaces, or fall back to standard whitespace.
var (
	leadingFourPerEmMentionRe = regexp.MustCompile("^@[^\r\n@]+\u2005+")
	leadingAtMentionRe        = regexp.MustCompile("^@[^ \t\r\n\f\u00a0\u2005\u3000]+(?:[ \t\r\n\f\u00a0\u2005\u3000]+|$)")
)

const (
	maxStreamContentBytes  = 20000 // WeCom AI Bot stream.content limit is 20480 UTF-8 bytes
	maxProactiveChunkBytes = 4000  // Safe UTF-8 chunk size for aibot_send_msg markdown overflow

	maxInboundImages     = 10
	maxInboundTotalBytes = 40 * 1024 * 1024 // 40 MiB aggregate cap per inbound mixed message
	inMemDedupTTL        = 15 * time.Minute
	inMemDedupCap        = 4096
	approvalCacheTTL     = 30 * time.Minute
	approvalCacheCap     = 2048

	// WeCom template_card text limits (conservative rune caps to prevent API rejections).
	cardMaxTitleRunes    = 26
	cardMaxDescRunes     = 30
	cardMaxSubTitleRunes = 112
	cardMaxQuoteRunes    = 160
	cardMaxFieldKeyRunes = 16
	cardMaxFieldValRunes = 40
)

type wecomTaskMapping struct {
	approvalID string
	createdAt  time.Time
}

type wecomApprovalRecipient struct {
	approverID string
	taskID     string
}

type wecomApprovalOutcome struct {
	label     string
	title     string
	reason    string
	requester string
	operator  string
	updatedAt time.Time
}

// Driver implements the WeCom AI Bot WebSocket long-connection channel (`type: wecom`).
// It connects outbound to wss://openws.work.weixin.qq.com using bot_id + secret (no public URL
// or webhook needed), supporting DM & group chats, native streaming responses, interactive
// template_card approvals, encrypted media downloads, and chunked WS media uploads.
type Driver struct {
	cfg        *config.ChannelConfig
	ws         *wsClient
	broker     *channel.ApprovalBroker
	httpClient *http.Client

	mu               sync.Mutex
	onMsg            func(context.Context, channel.InboundMessage)
	logf             func(format string, args ...any)
	state            *channel.StateStore
	runCtx           context.Context
	seenMsgs         map[string]time.Time
	taskToApproval   map[string]wecomTaskMapping
	approvalOutcomes map[string]wecomApprovalOutcome
}

// New creates a new WeCom AI Bot WebSocket Driver.
func New(cfg *config.ChannelConfig, httpClient *http.Client) *Driver {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	d := &Driver{
		cfg:              cfg,
		broker:           channel.NewApprovalBroker(),
		httpClient:       httpClient,
		seenMsgs:         make(map[string]time.Time),
		taskToApproval:   make(map[string]wecomTaskMapping),
		approvalOutcomes: make(map[string]wecomApprovalOutcome),
	}
	d.ws = newWSClient(cfg.Name, cfg.EffectiveWeComWSURL(), cfg.BotID, cfg.Secret, httpClient, d.handleCallback)
	return d
}

func (d *Driver) Name() string                  { return d.cfg.Name }
func (d *Driver) Config() *config.ChannelConfig { return d.cfg }
func (d *Driver) RegisterHTTP(*http.ServeMux)   {} // Pure outbound WebSocket; no HTTP endpoint required

// SetLogger implements channel.LoggerAware.
func (d *Driver) SetLogger(logf func(format string, args ...any)) {
	d.mu.Lock()
	d.logf = logf
	d.mu.Unlock()
	if d.ws != nil {
		d.ws.SetLogger(logf)
	}
}

func (d *Driver) log(format string, args ...any) {
	d.mu.Lock()
	fn := d.logf
	d.mu.Unlock()
	if fn != nil {
		fn(format, args...)
	}
}

func (d *Driver) baseContext() context.Context {
	d.mu.Lock()
	ctx := d.runCtx
	d.mu.Unlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (d *Driver) Capabilities() channel.Capabilities {
	return channel.Capabilities{
		Streaming:       d.cfg.Streaming,
		RichCards:       true,
		FileUpload:      true,
		ImageUpload:     true,
		HistoryRead:     false,
		Reactions:       false,
		GroupChats:      true,
		InteractiveCard: true,
		MarkdownDialect: "WeCom AI Bot Markdown (headings, bold, italic, lists, links, inline/fenced code blocks, blockquotes)",
		MaxMessageBytes: maxStreamContentBytes,
	}
}

func (d *Driver) Start(ctx context.Context, onMessage func(context.Context, channel.InboundMessage)) error {
	d.mu.Lock()
	d.onMsg = onMessage
	d.runCtx = ctx
	d.mu.Unlock()
	return d.ws.Run(ctx)
}

func (d *Driver) Close() error {
	if d.ws != nil {
		return d.ws.Close()
	}
	return nil
}

func (d *Driver) OnSessionReset(sessionKey string) {
	d.broker.ClearSession(sessionKey)
}

func (d *Driver) AttachStateStore(st *channel.StateStore) {
	d.mu.Lock()
	d.state = st
	d.mu.Unlock()
	d.broker.AttachStateStore(st)
}

func (d *Driver) NewResponder(_ context.Context, inbound channel.InboundMessage) (channel.TurnResponder, error) {
	reqID, _ := inbound.DriverContext.(string)
	return &wecomStreamResponder{
		driver:   d,
		inbound:  inbound,
		reqID:    reqID,
		streamID: generateReqID("stream"),
		buf:      channel.NewStreamBuffer(),
	}, nil
}

// ToolsForTurn exposes capabilities natively supported by WeCom AI Bot long connections:
// channel__send_file, channel__send_image (via WS chunked upload), and channel__wecom_send_card.
// Unsupported capabilities (channel__read_history, channel__react, channel__feishu_*) are omitted.
func (d *Driver) ToolsForTurn(inbound channel.InboundMessage, _ channel.TurnResponder) []tools.Tool {
	targetChat := proactiveTarget(inbound)
	h := &wecomTurnHandles{driver: d, chatID: targetChat, isGroup: inbound.IsGroup}
	list := channel.BuildCommonTools(channel.CommonToolHandlers{
		FileSender:  h,
		ImageSender: h,
	})
	list = append(list, &wecomSendCardTool{driver: d, chatID: targetChat, isGroup: inbound.IsGroup})
	return list
}

func proactiveTarget(in channel.InboundMessage) string {
	if in.IsGroup && in.ChatID != "" {
		return in.ChatID
	}
	if in.SenderID != "" {
		return in.SenderID
	}
	return in.ChatID
}

// markSeenInMem deduplicates callbacks before heavy media downloads without colliding
// with Runtime's persistent StateStore.MarkSeen(msg.MessageID).
func (d *Driver) markSeenInMem(key string) bool {
	if key == "" {
		return true
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if ts, ok := d.seenMsgs[key]; ok && now.Sub(ts) < inMemDedupTTL {
		return false
	}
	cutoff := now.Add(-inMemDedupTTL)
	if len(d.seenMsgs) >= inMemDedupCap {
		for k, ts := range d.seenMsgs {
			if ts.Before(cutoff) {
				delete(d.seenMsgs, k)
			}
		}
		if len(d.seenMsgs) >= inMemDedupCap {
			// Evict oldest entry to keep cache bounded.
			var oldestKey string
			var oldestTS time.Time
			for k, ts := range d.seenMsgs {
				if oldestKey == "" || ts.Before(oldestTS) {
					oldestKey = k
					oldestTS = ts
				}
			}
			if oldestKey != "" {
				delete(d.seenMsgs, oldestKey)
			}
		}
	}
	d.seenMsgs[key] = now
	return true
}

func (d *Driver) markEventSeen(key string) bool {
	if key == "" {
		return true
	}
	d.mu.Lock()
	st := d.state
	d.mu.Unlock()
	if st != nil {
		return st.MarkSeen(key, inMemDedupTTL)
	}
	return d.markSeenInMem(key)
}

// --- Inbound WebSocket Callbacks ---

type callbackMsgBody struct {
	MsgID    string `json:"msgid"`
	AIBotID  string `json:"aibotid"`
	ChatID   string `json:"chatid"`
	ChatType string `json:"chattype"` // "single" | "group"
	From     struct {
		UserID string `json:"userid"`
	} `json:"from"`
	MsgType string `json:"msgtype"` // "text" | "image" | "file" | "voice" | "mixed"
	Text    *struct {
		Content string `json:"content"`
	} `json:"text"`
	Voice *struct {
		Content string `json:"content"`
	} `json:"voice"`
	Image *struct {
		URL    string `json:"url"`
		AESKey string `json:"aeskey"`
	} `json:"image"`
	File *struct {
		URL      string `json:"url"`
		AESKey   string `json:"aeskey"`
		Filename string `json:"filename"`
	} `json:"file"`
	Mixed *struct {
		MsgItem []struct {
			MsgType string `json:"msgtype"`
			Text    *struct {
				Content string `json:"content"`
			} `json:"text"`
			Image *struct {
				URL    string `json:"url"`
				AESKey string `json:"aeskey"`
			} `json:"image"`
		} `json:"msg_item"`
	} `json:"mixed"`
	Quote *struct {
		MsgType string `json:"msgtype"`
		Text    *struct {
			Content string `json:"content"`
		} `json:"text"`
		Voice *struct {
			Content string `json:"content"`
		} `json:"voice"`
	} `json:"quote"`
}

type callbackEventBody struct {
	MsgID    string `json:"msgid"`
	ChatID   string `json:"chatid"`
	ChatType string `json:"chattype"`
	From     struct {
		UserID string `json:"userid"`
	} `json:"from"`
	Event struct {
		EventType         string `json:"eventtype"`
		EventKey          string `json:"event_key"`
		EventKeyAlt       string `json:"eventkey"`
		TaskID            string `json:"task_id"`
		UserID            string `json:"user_id"`
		Reason            string `json:"reason"`
		TemplateCardEvent *struct {
			EventKey    string `json:"event_key"`
			EventKeyAlt string `json:"eventkey"`
			TaskID      string `json:"task_id"`
		} `json:"template_card_event"`
	} `json:"event"`
}

func (d *Driver) handleCallback(ctx context.Context, frame wsFrame) {
	switch frame.Cmd {
	case cmdMsgCallback:
		d.processMsgCallback(ctx, frame.Headers.ReqID, frame.Body)
	case cmdEventCallback:
		d.processEventCallback(ctx, frame.Headers.ReqID, frame.Body)
	}
}

func (d *Driver) processEventCallback(ctx context.Context, reqID string, rawBody json.RawMessage) {
	var ev callbackEventBody
	if err := json.Unmarshal(rawBody, &ev); err != nil {
		d.log("[channel:%s] wecom event unmarshal error: %v", d.cfg.Name, err)
		return
	}
	switch ev.Event.EventType {
	case "enter_chat":
		if ev.MsgID != "" && !d.markEventSeen("wecom_enter_chat:"+ev.MsgID) {
			return
		}
		if !d.cfg.AllowsUser(strings.TrimSpace(ev.From.UserID)) {
			return
		}
		if wm := strings.TrimSpace(d.cfg.WelcomeMessage); wm != "" && reqID != "" {
			if err := d.ws.RespondWelcome(ctx, reqID, wm); err != nil {
				d.log("[channel:%s] wecom send welcome error: %v", d.cfg.Name, err)
			}
		}

	case "disconnected_event":
		reason := strings.TrimSpace(ev.Event.Reason)
		if reason == "" {
			reason = "another connection may have subscribed with the same bot_id"
		}
		d.log("[channel:%s] wecom disconnected_event received: %s", d.cfg.Name, reason)

	case "template_card_event":
		taskID := strings.TrimSpace(ev.Event.TaskID)
		eventKey := strings.TrimSpace(ev.Event.EventKey)
		if eventKey == "" {
			eventKey = strings.TrimSpace(ev.Event.EventKeyAlt)
		}
		if ev.Event.TemplateCardEvent != nil {
			if t := strings.TrimSpace(ev.Event.TemplateCardEvent.TaskID); t != "" {
				taskID = t
			}
			if k := strings.TrimSpace(ev.Event.TemplateCardEvent.EventKey); k != "" {
				eventKey = k
			} else if k := strings.TrimSpace(ev.Event.TemplateCardEvent.EventKeyAlt); k != "" {
				eventKey = k
			}
		}
		operator := strings.TrimSpace(ev.From.UserID)
		if operator == "" {
			operator = strings.TrimSpace(ev.Event.UserID)
		}
		if taskID == "" || operator == "" {
			d.log("[channel:%s] wecom template_card_event ignored: missing task_id or operator", d.cfg.Name)
			return
		}
		dec, err := channel.ParseApprovalDecision(eventKey)
		if err != nil {
			d.log("[channel:%s] wecom template_card_event invalid decision %q: %v", d.cfg.Name, eventKey, err)
			return
		}
		approvalID := d.resolveTaskApprovalID(taskID)
		pending, err := d.broker.Resolve(approvalID, dec, operator, d.cfg, true)
		if err != nil {
			if errors.Is(err, channel.ErrApprovalNotFound) && reqID != "" {
				if outcome, ok := d.getApprovalOutcome(approvalID); ok {
					updatedCard := buildUserApprovalResultCard(taskID, outcome.label, outcome.title, outcome.reason, outcome.requester, outcome.operator)
					if uerr := d.ws.RespondUpdateCard(ctx, reqID, updatedCard); uerr != nil {
						d.log("[channel:%s] wecom update stale approval card failed (task=%s): %v", d.cfg.Name, taskID, uerr)
					}
					return
				}
			}
			d.log("[channel:%s] wecom approval resolve failed (task=%s, operator=%s): %v", d.cfg.Name, taskID, operator, err)
			return
		}

		if pending.Kind == channel.ApprovalKindAgent {
			label := dec.UserApprovalLabel()
			d.putApprovalOutcome(approvalID, wecomApprovalOutcome{
				label:     label,
				title:     pending.Title,
				reason:    pending.Reason,
				requester: pending.RequesterID,
				operator:  operator,
			})
			if reqID != "" {
				updatedCard := buildUserApprovalResultCard(taskID, label, pending.Title, pending.Reason, pending.RequesterID, operator)
				if err := d.ws.RespondUpdateCard(ctx, reqID, updatedCard); err != nil {
					d.log("[channel:%s] wecom update user approval card failed (task=%s): %v", d.cfg.Name, taskID, err)
				}
			}
			return
		}

		if reqID != "" {
			updatedCard := buildApprovalResultCard(taskID, dec.Label(), pending.Request.ToolName, pending.Request.Summary, operator)
			if err := d.ws.RespondUpdateCard(ctx, reqID, updatedCard); err != nil {
				d.log("[channel:%s] wecom update approval card failed (task=%s): %v", d.cfg.Name, taskID, err)
			}
		}
	}
}

func (d *Driver) processMsgCallback(ctx context.Context, reqID string, rawBody json.RawMessage) {
	var msg callbackMsgBody
	if err := json.Unmarshal(rawBody, &msg); err != nil {
		d.log("[channel:%s] wecom msg unmarshal error: %v", d.cfg.Name, err)
		return
	}
	senderID := strings.TrimSpace(msg.From.UserID)
	if senderID == "" {
		d.log("[channel:%s] wecom msg ignored: empty from.userid (msgid=%s)", d.cfg.Name, msg.MsgID)
		return
	}

	isGroup := strings.EqualFold(msg.ChatType, "group")
	chatID := strings.TrimSpace(msg.ChatID)
	if chatID == "" {
		chatID = senderID
	}

	// Enforce ACL & group policy BEFORE dedup and media downloads so unauthorized
	// senders cannot trigger media fetches or decrypt work.
	if !d.cfg.AllowsUser(senderID) {
		return
	}
	if isGroup {
		if !d.cfg.AllowsChat(chatID) {
			return
		}
		if d.cfg.EffectiveGroupPolicy() == config.GroupPolicyDisabled {
			return
		}
	}

	// Deduplicate retried callbacks in-memory before downloading media.
	if msg.MsgID != "" && !d.markSeenInMem(msg.MsgID) {
		return
	}

	var (
		textParts      []string
		attachments    []channel.InboundAttachment
		mediaFailed    bool
		totalMediaSize int64
		imageCount     int
	)

	dlCtx, dlCancel := context.WithTimeout(ctx, 30*time.Second)
	defer dlCancel()

	switch msg.MsgType {
	case "text":
		if msg.Text != nil && strings.TrimSpace(msg.Text.Content) != "" {
			textParts = append(textParts, strings.TrimSpace(msg.Text.Content))
		}
	case "voice":
		if msg.Voice != nil && strings.TrimSpace(msg.Voice.Content) != "" {
			textParts = append(textParts, strings.TrimSpace(msg.Voice.Content))
		}
	case "image":
		if msg.Image != nil && msg.Image.URL != "" {
			att, err := d.downloadEncryptedMedia(dlCtx, "image", msg.Image.URL, msg.Image.AESKey, "")
			if err != nil {
				d.log("[channel:%s] wecom image download failed (%s): %v", d.cfg.Name, config.RedactURL(msg.Image.URL), err)
				mediaFailed = true
			} else {
				attachments = append(attachments, att)
			}
		}
	case "file":
		if msg.File != nil && msg.File.URL != "" {
			att, err := d.downloadEncryptedMedia(dlCtx, "file", msg.File.URL, msg.File.AESKey, msg.File.Filename)
			if err != nil {
				d.log("[channel:%s] wecom file download failed (%s): %v", d.cfg.Name, config.RedactURL(msg.File.URL), err)
				mediaFailed = true
			} else {
				attachments = append(attachments, att)
			}
		}
	case "mixed":
		if msg.Mixed != nil {
			for _, it := range msg.Mixed.MsgItem {
				switch it.MsgType {
				case "text":
					if it.Text != nil && strings.TrimSpace(it.Text.Content) != "" {
						textParts = append(textParts, strings.TrimSpace(it.Text.Content))
					}
				case "image":
					if it.Image == nil || it.Image.URL == "" {
						continue
					}
					if imageCount >= maxInboundImages || totalMediaSize >= maxInboundTotalBytes {
						d.log("[channel:%s] wecom mixed message image skipped: exceeded inbound limit (count=%d, bytes=%d)",
							d.cfg.Name, imageCount, totalMediaSize)
						mediaFailed = true
						continue
					}
					att, err := d.downloadEncryptedMedia(dlCtx, "image", it.Image.URL, it.Image.AESKey, "")
					if err != nil {
						d.log("[channel:%s] wecom mixed image download failed (%s): %v", d.cfg.Name, config.RedactURL(it.Image.URL), err)
						mediaFailed = true
						continue
					}
					if totalMediaSize+int64(len(att.Data)) > maxInboundTotalBytes {
						d.log("[channel:%s] wecom mixed message image dropped: exceeds aggregate 40 MiB cap", d.cfg.Name)
						mediaFailed = true
						continue
					}
					imageCount++
					totalMediaSize += int64(len(att.Data))
					attachments = append(attachments, att)
				}
			}
		}
	default:
		d.log("[channel:%s] wecom unsupported msgtype %q ignored (msgid=%s)", d.cfg.Name, msg.MsgType, msg.MsgID)
		return
	}

	text := strings.TrimSpace(strings.Join(textParts, "\n"))
	if isGroup {
		text = stripLeadingAtMention(text)
	}

	var quotedText string
	if msg.Quote != nil {
		if msg.Quote.Text != nil && strings.TrimSpace(msg.Quote.Text.Content) != "" {
			quotedText = strings.TrimSpace(msg.Quote.Text.Content)
		} else if msg.Quote.Voice != nil && strings.TrimSpace(msg.Quote.Voice.Content) != "" {
			quotedText = strings.TrimSpace(msg.Quote.Voice.Content)
		}
	}

	if text == "" && len(attachments) == 0 {
		if mediaFailed && reqID != "" {
			_ = d.ws.RespondStream(ctx, reqID, generateReqID("stream"),
				"⚠️ 附件下载或解密失败（可能超过 20 MB 限制或链接已过期），请重新发送。", true)
		}
		return
	}

	d.mu.Lock()
	cb := d.onMsg
	d.mu.Unlock()
	if cb == nil {
		return
	}

	cb(context.Background(), channel.InboundMessage{
		ChannelName:   d.cfg.Name,
		ChannelType:   config.ChannelTypeWeCom,
		MessageID:     msg.MsgID,
		ChatID:        chatID,
		ThreadKey:     chatID,
		IsGroup:       isGroup,
		MentionedBot:  true, // WeCom AI Bot only pushes group messages when mentioned
		SenderID:      senderID,
		Text:          text,
		QuotedText:    quotedText,
		Attachments:   attachments,
		ReceivedAt:    time.Now().UTC(),
		DriverContext: reqID,
	})
}

func (d *Driver) validateMediaURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return errors.New("invalid media URL")
	}
	scheme := strings.ToLower(u.Scheme)
	requireHTTPS := strings.HasPrefix(strings.ToLower(d.cfg.EffectiveWeComWSURL()), "wss://")
	if requireHTTPS {
		if scheme != "https" {
			return fmt.Errorf("media URL scheme %q rejected (https required)", u.Scheme)
		}
		return nil
	}
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("media URL scheme %q rejected (http/https required)", u.Scheme)
	}
	return nil
}

func (d *Driver) mediaHTTPClient() *http.Client {
	cp := *d.httpClient
	oldCheck := cp.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("stopped after 5 redirects")
		}
		if err := d.validateMediaURL(req.URL.String()); err != nil {
			return err
		}
		if oldCheck != nil {
			return oldCheck(req, via)
		}
		return nil
	}
	return &cp
}

func (d *Driver) downloadEncryptedMedia(ctx context.Context, kind, mediaURL, aesKey, fallbackName string) (channel.InboundAttachment, error) {
	if err := d.validateMediaURL(mediaURL); err != nil {
		return channel.InboundAttachment{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return channel.InboundAttachment{}, err
	}
	resp, err := d.mediaHTTPClient().Do(req)
	if err != nil {
		return channel.InboundAttachment{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return channel.InboundAttachment{}, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}

	hasKey := strings.TrimSpace(aesKey) != ""
	maxWireBytes := int64(session.MaxAssetBytes)
	if hasKey {
		// Encrypted ciphertext of a 20 MiB plaintext includes up to pkcs7BlockSize (32) bytes of padding.
		maxWireBytes += pkcs7BlockSize
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWireBytes+1))
	if err != nil {
		return channel.InboundAttachment{}, err
	}
	if len(raw) == 0 {
		return channel.InboundAttachment{}, errors.New("empty media payload")
	}
	if int64(len(raw)) > maxWireBytes {
		return channel.InboundAttachment{}, fmt.Errorf("media exceeds max size (%d bytes)", session.MaxAssetBytes)
	}

	data := raw
	if hasKey {
		dec, err := DecryptMedia(aesKey, raw)
		if err != nil {
			return channel.InboundAttachment{}, err
		}
		data = dec
	}
	if len(data) == 0 {
		return channel.InboundAttachment{}, errors.New("decrypted media payload is empty")
	}
	if len(data) > session.MaxAssetBytes {
		return channel.InboundAttachment{}, fmt.Errorf("decrypted media exceeds max size (%d bytes)", session.MaxAssetBytes)
	}

	mimeType := http.DetectContentType(data[:min(len(data), 512)])
	filename := strings.TrimSpace(fallbackName)
	if filename == "" {
		if cd := resp.Header.Get("Content-Disposition"); cd != "" {
			if _, params, perr := mime.ParseMediaType(cd); perr == nil && params["filename"] != "" {
				filename = params["filename"]
			}
		}
	}
	if filename == "" {
		if kind == "image" {
			filename = defaultImageFilename(mimeType)
		} else {
			filename = "attachment.bin"
		}
	}
	return channel.InboundAttachment{
		Kind:     kind,
		Filename: filename,
		MIMEType: mimeType,
		Data:     data,
	}, nil
}

func defaultImageFilename(mimeType string) string {
	switch {
	case strings.HasPrefix(mimeType, "image/png"):
		return "image.png"
	case strings.HasPrefix(mimeType, "image/gif"):
		return "image.gif"
	case strings.HasPrefix(mimeType, "image/webp"):
		return "image.webp"
	default:
		return "image.jpg"
	}
}

func stripLeadingAtMention(text string) string {
	if leadingFourPerEmMentionRe.MatchString(text) {
		return strings.TrimSpace(leadingFourPerEmMentionRe.ReplaceAllString(text, ""))
	}
	return strings.TrimSpace(leadingAtMentionRe.ReplaceAllString(text, ""))
}

// --- Native Streaming Responder & Interactive Template Card Approver ---

type wecomStreamResponder struct {
	driver   *Driver
	inbound  channel.InboundMessage
	reqID    string
	streamID string
	buf      *channel.StreamBuffer

	// sendMu strictly serializes streaming flush writes and Finish so finish:false
	// can never overtake or arrive after finish:true.
	sendMu sync.Mutex
}

// OnRunStart implements channel.SessionAwareResponder so an initial "思考中…" frame
// is sent immediately when an LLM turn begins (satisfying WeCom's initial callback timeout
// without flashing a streaming frame for instant slash commands).
func (r *wecomStreamResponder) OnRunStart(_, _, _, _, _ string) {
	if r.driver.cfg.Streaming {
		r.flushStream(true)
	}
}

func (r *wecomStreamResponder) OnThinkingDelta(text string) {
	if r.buf.OnThinkingDelta(text, 500*time.Millisecond) && r.driver.cfg.Streaming {
		r.flushStream(false)
	}
}

func (r *wecomStreamResponder) OnTextDelta(text string) {
	if r.buf.OnTextDelta(text, 150*time.Millisecond) && r.driver.cfg.Streaming {
		r.flushStream(false)
	}
}

func (r *wecomStreamResponder) OnToolCallStart(_, _, summary string) {
	r.buf.OnToolCallStart(summary)
	if r.driver.cfg.Streaming {
		r.flushStream(true)
	}
}

func (r *wecomStreamResponder) OnToolCallResult(_, _ string, _ tools.Result) {
	r.buf.OnToolCallResult()
}

func (r *wecomStreamResponder) OnSubagentStart(targetAgent, _ string, _ int) {
	r.buf.OnSubagentStart(targetAgent)
	if r.driver.cfg.Streaming {
		r.flushStream(true)
	}
}

func (r *wecomStreamResponder) OnSubagentEnd(string, error) {
	r.buf.OnSubagentEnd()
}

func (r *wecomStreamResponder) OnUsage(llm.Usage) {}
func (r *wecomStreamResponder) OnTurnEnd(string)  {}

func (r *wecomStreamResponder) flushStream(force bool) {
	if r.reqID == "" {
		return
	}
	r.sendMu.Lock()
	defer r.sendMu.Unlock()

	snap, ok := r.buf.BeginFlush(force, 120*time.Millisecond)
	if !ok {
		return
	}
	content := channel.TruncateUTF8Bytes(snap, maxStreamContentBytes)
	fCtx, cancel := context.WithTimeout(r.driver.baseContext(), 5*time.Second)
	defer cancel()
	if err := r.driver.ws.RespondStream(fCtx, r.reqID, r.streamID, content, false); err != nil {
		r.driver.log("[channel:%s] wecom stream flush failed: %v", r.driver.cfg.Name, err)
	}
}

func (r *wecomStreamResponder) Finish(ctx context.Context, finalText string, turnErr error) error {
	r.sendMu.Lock()
	defer r.sendMu.Unlock()

	merged := r.buf.MarkFinished(finalText)
	out := channel.FormatFinalText(merged, turnErr)
	target := proactiveTarget(r.inbound)

	if r.reqID != "" {
		if len(out) <= maxStreamContentBytes {
			if err := r.driver.ws.RespondStream(ctx, r.reqID, r.streamID, out, true); err == nil {
				return nil
			} else {
				r.driver.log("[channel:%s] wecom RespondStream failed (%v); falling back to proactive send", r.driver.cfg.Name, err)
			}
		} else {
			head, rest := splitHeadUTF8(out, maxStreamContentBytes)
			if err := r.driver.ws.RespondStream(ctx, r.reqID, r.streamID, head, true); err == nil {
				return r.sendProactiveChunks(ctx, target, rest)
			} else {
				r.driver.log("[channel:%s] wecom RespondStream head failed (%v); falling back to proactive send", r.driver.cfg.Name, err)
			}
		}
	}
	return r.sendProactiveChunks(ctx, target, out)
}

func (r *wecomStreamResponder) sendProactiveChunks(ctx context.Context, target, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	for _, chunk := range channel.SplitUTF8Chunks(text, maxProactiveChunkBytes) {
		if err := r.driver.ws.SendProactive(ctx, target, r.inbound.IsGroup, map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]string{"content": chunk},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (r *wecomStreamResponder) Approver(sessionKey, requesterID string, isGroup bool) tools.Approver {
	targetChat := proactiveTarget(r.inbound)
	return &channel.BrokerApprover{
		Broker:      r.driver.broker,
		SessionKey:  sessionKey,
		RequesterID: requesterID,
		IsGroup:     isGroup,
		Timeout:     r.driver.cfg.EffectiveApprovalTimeout(),
		SendPrompt: func(ctx context.Context, p *channel.PendingApproval) error {
			card := buildApprovalPromptCard(p)
			return r.driver.ws.SendProactive(ctx, targetChat, r.inbound.IsGroup, map[string]any{
				"msgtype":       "template_card",
				"template_card": card,
			})
		},
		OnTimeout: func(ctx context.Context, p *channel.PendingApproval) {
			card := buildApprovalResultCard(p.ID+"_timeout", "⏰ 审批已超时（未执行）", p.Request.ToolName, p.Request.Summary, "系统")
			if err := r.driver.ws.SendProactive(ctx, targetChat, r.inbound.IsGroup, map[string]any{
				"msgtype":       "template_card",
				"template_card": card,
			}); err != nil {
				r.driver.log("[channel:%s] wecom approval timeout notice failed (task=%s): %v", r.driver.cfg.Name, p.ID, err)
			}
		},
		OnCancel: func(ctx context.Context, p *channel.PendingApproval) {
			card := buildApprovalResultCard(p.ID+"_cancel", "🚫 审批已取消（未执行）", p.Request.ToolName, p.Request.Summary, "系统")
			if err := r.driver.ws.SendProactive(ctx, targetChat, r.inbound.IsGroup, map[string]any{
				"msgtype":       "template_card",
				"template_card": card,
			}); err != nil {
				r.driver.log("[channel:%s] wecom approval cancel notice failed (task=%s): %v", r.driver.cfg.Name, p.ID, err)
			}
		},
	}
}

// UserApprovalRequester implements channel.UserApprovalCapableResponder so agents with
// approval_users can send separate proactive DM template_card prompts to each approver.
func (r *wecomStreamResponder) UserApprovalRequester(sessionKey, requesterID string, isGroup bool) tools.UserApprovalRequester {
	return &wecomUserApprovalRequester{
		driver:      r.driver,
		sessionKey:  sessionKey,
		requesterID: requesterID,
		isGroup:     isGroup,
	}
}

type wecomUserApprovalRequester struct {
	driver      *Driver
	sessionKey  string
	requesterID string
	isGroup     bool
}

func (u *wecomUserApprovalRequester) RequestUserApproval(ctx context.Context, req tools.UserApprovalRequest) (tools.UserApprovalResult, error) {
	d := u.driver
	p := d.broker.RegisterUserApproval("", u.sessionKey, u.requesterID, u.isGroup, req)
	if len(p.AllowedApprovers) == 0 {
		d.broker.Cancel(p.ID)
		return tools.UserApprovalResult{}, errors.New("no valid approval_users configured")
	}

	var (
		recipients []wecomApprovalRecipient
		sendErrs   []string
	)
	for i, approverID := range p.AllowedApprovers {
		if _, alreadyDone := d.getApprovalOutcome(p.ID); alreadyDone {
			break
		}
		taskID := fmt.Sprintf("%s_%d", p.ID, i)
		d.putTaskMapping(taskID, p.ID)
		card := buildUserApprovalPromptCard(taskID, p)
		if err := d.ws.SendProactive(ctx, approverID, false, map[string]any{
			"msgtype":       "template_card",
			"template_card": card,
		}); err != nil {
			d.deleteTaskMapping(taskID)
			d.log("[channel:%s] wecom send approval card to %s failed: %v", d.cfg.Name, approverID, err)
			sendErrs = append(sendErrs, fmt.Sprintf("%s: %v", approverID, err))
			continue
		}
		recipients = append(recipients, wecomApprovalRecipient{approverID: approverID, taskID: taskID})
	}
	if len(recipients) == 0 {
		d.broker.Cancel(p.ID)
		return tools.UserApprovalResult{}, fmt.Errorf("failed to deliver approval card to any approval_users (%s)", strings.Join(sendErrs, "; "))
	}

	decision, operatorID, err := d.broker.Wait(ctx, p, d.cfg.EffectiveApprovalTimeout())
	if err != nil {
		label := "🚫 已取消"
		suffix := "_cancel"
		if errors.Is(err, channel.ErrApprovalTimeout) {
			label = "⏰ 已超时"
			suffix = "_timeout"
		}
		d.putApprovalOutcome(p.ID, wecomApprovalOutcome{
			label:     label,
			title:     p.Title,
			reason:    p.Reason,
			requester: p.RequesterID,
			operator:  "系统",
		})
		cbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		for _, rec := range recipients {
			notice := buildUserApprovalResultCard(rec.taskID+suffix, label, p.Title, p.Reason, p.RequesterID, "系统")
			if serr := d.ws.SendProactive(cbCtx, rec.approverID, false, map[string]any{
				"msgtype":       "template_card",
				"template_card": notice,
			}); serr != nil {
				d.log("[channel:%s] wecom user approval %s notice to %s failed: %v", d.cfg.Name, suffix, rec.approverID, serr)
			}
		}
		cancel()
		if errors.Is(err, channel.ErrApprovalTimeout) {
			return tools.UserApprovalResult{Approved: false, Reason: "timed out"}, tools.ErrApprovalTimeout
		}
		return tools.UserApprovalResult{}, err
	}

	label := decision.UserApprovalLabel()
	cbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	for _, rec := range recipients {
		if rec.approverID == operatorID {
			continue
		}
		notice := buildUserApprovalResultCard(rec.taskID+"_done", label, p.Title, p.Reason, p.RequesterID, operatorID)
		if serr := d.ws.SendProactive(cbCtx, rec.approverID, false, map[string]any{
			"msgtype":       "template_card",
			"template_card": notice,
		}); serr != nil {
			d.log("[channel:%s] wecom sibling user approval notice to %s failed: %v", d.cfg.Name, rec.approverID, serr)
		}
	}
	cancel()

	return tools.UserApprovalResult{
		Approved:   decision == channel.DecisionOnce || decision == channel.DecisionSession,
		ApproverID: operatorID,
	}, nil
}

func (d *Driver) putTaskMapping(taskID, approvalID string) {
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.taskToApproval) >= approvalCacheCap {
		cutoff := now.Add(-approvalCacheTTL)
		for k, v := range d.taskToApproval {
			if v.createdAt.Before(cutoff) {
				delete(d.taskToApproval, k)
			}
		}
		if len(d.taskToApproval) >= approvalCacheCap {
			var oldestKey string
			var oldestTS time.Time
			for k, v := range d.taskToApproval {
				if oldestKey == "" || v.createdAt.Before(oldestTS) {
					oldestKey = k
					oldestTS = v.createdAt
				}
			}
			if oldestKey != "" {
				delete(d.taskToApproval, oldestKey)
			}
		}
	}
	d.taskToApproval[taskID] = wecomTaskMapping{approvalID: approvalID, createdAt: now}
}

func (d *Driver) deleteTaskMapping(taskID string) {
	d.mu.Lock()
	delete(d.taskToApproval, taskID)
	d.mu.Unlock()
}

func (d *Driver) resolveTaskApprovalID(taskID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m, ok := d.taskToApproval[taskID]; ok && m.approvalID != "" {
		return m.approvalID
	}
	return taskID
}

func (d *Driver) putApprovalOutcome(approvalID string, outcome wecomApprovalOutcome) {
	now := time.Now()
	outcome.updatedAt = now
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.approvalOutcomes) >= approvalCacheCap {
		cutoff := now.Add(-approvalCacheTTL)
		for k, v := range d.approvalOutcomes {
			if v.updatedAt.Before(cutoff) {
				delete(d.approvalOutcomes, k)
			}
		}
		if len(d.approvalOutcomes) >= approvalCacheCap {
			var oldestKey string
			var oldestTS time.Time
			for k, v := range d.approvalOutcomes {
				if oldestKey == "" || v.updatedAt.Before(oldestTS) {
					oldestKey = k
					oldestTS = v.updatedAt
				}
			}
			if oldestKey != "" {
				delete(d.approvalOutcomes, oldestKey)
			}
		}
	}
	d.approvalOutcomes[approvalID] = outcome
}

func (d *Driver) getApprovalOutcome(approvalID string) (wecomApprovalOutcome, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	o, ok := d.approvalOutcomes[approvalID]
	if !ok || time.Since(o.updatedAt) >= approvalCacheTTL {
		return wecomApprovalOutcome{}, false
	}
	return o, true
}

func buildUserApprovalPromptCard(taskID string, p *channel.PendingApproval) map[string]any {
	mainTitle := map[string]string{
		"title": clampRunes("敏感操作审批", cardMaxTitleRunes),
	}
	if title := singleLineText(p.Title); title != "" {
		mainTitle["desc"] = clampRunes(title, cardMaxDescRunes)
	}
	card := map[string]any{
		"card_type":  "button_interaction",
		"task_id":    taskID,
		"main_title": mainTitle,
		"button_list": []any{
			map[string]any{"text": "批准", "style": 1, "key": string(channel.DecisionOnce)},
			map[string]any{"text": "拒绝", "style": 3, "key": string(channel.DecisionDeny)},
		},
	}
	if reason := singleLineText(p.Reason); reason != "" {
		card["sub_title_text"] = clampRunes(reason, cardMaxSubTitleRunes)
	}
	var fields []map[string]string
	if req := singleLineText(p.RequesterID); req != "" {
		fields = append(fields, map[string]string{"keyname": "发起人", "value": clampRunes(req, cardMaxFieldValRunes)})
	}
	if ag := singleLineText(p.AgentName); ag != "" {
		fields = append(fields, map[string]string{"keyname": "Agent", "value": clampRunes(ag, cardMaxFieldValRunes)})
	}
	if len(fields) > 0 {
		card["horizontal_content_list"] = fields
	}
	if detail := strings.TrimSpace(p.Details); detail != "" {
		card["quote_area"] = map[string]any{
			"type":       0,
			"title":      "操作详情",
			"quote_text": clampRunes(detail, cardMaxQuoteRunes),
		}
	}
	return card
}

func buildUserApprovalResultCard(taskID, label, title, reason, requester, operator string) map[string]any {
	mainTitle := map[string]string{
		"title": clampRunes("敏感操作审批 — "+label, cardMaxTitleRunes),
	}
	if t := singleLineText(title); t != "" {
		mainTitle["desc"] = clampRunes(t, cardMaxDescRunes)
	}
	card := map[string]any{
		"card_type":  "text_notice",
		"task_id":    taskID,
		"main_title": mainTitle,
	}
	if r := singleLineText(reason); r != "" {
		card["sub_title_text"] = clampRunes(r, cardMaxSubTitleRunes)
	}
	var fields []map[string]string
	if req := singleLineText(requester); req != "" {
		fields = append(fields, map[string]string{"keyname": "发起人", "value": clampRunes(req, cardMaxFieldValRunes)})
	}
	if op := singleLineText(operator); op != "" {
		fields = append(fields, map[string]string{"keyname": "审批人", "value": clampRunes(op, cardMaxFieldValRunes)})
	}
	if len(fields) > 0 {
		card["horizontal_content_list"] = fields
	}
	return card
}

func buildApprovalPromptCard(p *channel.PendingApproval) map[string]any {
	card := map[string]any{
		"card_type": "button_interaction",
		"task_id":   p.ID,
		"main_title": map[string]string{
			"title": clampRunes("需要确认操作", cardMaxTitleRunes),
			"desc":  clampRunes(p.Request.ToolName, cardMaxDescRunes),
		},
		"sub_title_text": clampRunes(singleLineText(p.Request.Summary), cardMaxSubTitleRunes),
		"button_list": []any{
			map[string]any{"text": "同意一次", "style": 1, "key": string(channel.DecisionOnce)},
			map[string]any{"text": "本会话允许", "style": 2, "key": string(channel.DecisionSession)},
			map[string]any{"text": "拒绝", "style": 3, "key": string(channel.DecisionDeny)},
		},
	}
	if detail := strings.TrimSpace(p.Request.Detail); detail != "" {
		card["quote_area"] = map[string]any{
			"type":       0,
			"title":      "操作详情",
			"quote_text": clampRunes(detail, cardMaxQuoteRunes),
		}
	}
	return card
}

func buildApprovalResultCard(taskID, label, toolName, summary, operator string) map[string]any {
	card := map[string]any{
		"card_type": "text_notice",
		"task_id":   taskID,
		"main_title": map[string]string{
			"title": clampRunes("工具执行审批 — "+label, cardMaxTitleRunes),
			"desc":  clampRunes(toolName, cardMaxDescRunes),
		},
		"sub_title_text": clampRunes(singleLineText(summary), cardMaxSubTitleRunes),
		"horizontal_content_list": []any{
			map[string]string{"keyname": "审批人", "value": clampRunes(operator, cardMaxFieldValRunes)},
		},
	}
	return card
}

func singleLineText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func clampRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= maxRunes {
		return string(runes)
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

// --- Dynamic Channel Tools (WS Chunked Upload + Template Card) ---

type wecomTurnHandles struct {
	driver  *Driver
	chatID  string
	isGroup bool
}

func (h *wecomTurnHandles) SendFile(ctx context.Context, filename string, data []byte, _ string) (string, error) {
	mediaID, err := h.driver.ws.UploadMedia(ctx, "file", filename, data)
	if err != nil {
		return "", err
	}
	if err := h.driver.ws.SendProactive(ctx, h.chatID, h.isGroup, map[string]any{
		"msgtype": "file",
		"file":    map[string]string{"media_id": mediaID},
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("Uploaded and sent file %s via WeCom AI Bot (media_id=%s).", filename, mediaID), nil
}

func (h *wecomTurnHandles) SendImage(ctx context.Context, filename string, data []byte, _ string) (string, error) {
	mediaID, err := h.driver.ws.UploadMedia(ctx, "image", filename, data)
	if err != nil {
		return "", err
	}
	if err := h.driver.ws.SendProactive(ctx, h.chatID, h.isGroup, map[string]any{
		"msgtype": "image",
		"image":   map[string]string{"media_id": mediaID},
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("Uploaded and sent image %s via WeCom AI Bot (media_id=%s).", filename, mediaID), nil
}

// wecomSendCardTool exposes WeCom AI Bot's native text_notice template_card format.
type wecomSendCardTool struct {
	driver  *Driver
	chatID  string
	isGroup bool
}

func (t *wecomSendCardTool) Name() string { return "channel__wecom_send_card" }
func (t *wecomSendCardTool) Description() string {
	return "Send a WeCom text_notice template_card with title, optional emphasis metric, key-value fields, and optional link."
}
func (t *wecomSendCardTool) Mutating() bool { return false }
func (t *wecomSendCardTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "title": { "type": "string", "description": "Card main title." },
    "desc": { "type": "string", "description": "Optional subtitle/description." },
    "emphasis_title": { "type": "string", "description": "Optional large highlighted metric/value." },
    "emphasis_desc": { "type": "string", "description": "Optional caption below the highlighted metric." },
    "fields": {
      "type": "array",
      "description": "Optional key-value rows (up to 6).",
      "items": {
        "type": "object",
        "properties": {
          "key": { "type": "string" },
          "value": { "type": "string" }
        },
        "required": ["key", "value"]
      }
    },
    "url": { "type": "string", "description": "Optional http(s) URL opened when clicking the card." }
  },
  "required": ["title"]
}`)
}
func (t *wecomSendCardTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Title string `json:"title"`
	}
	_ = json.Unmarshal(args, &in)
	return fmt.Sprintf("channel__wecom_send_card %q", in.Title), ""
}
func (t *wecomSendCardTool) Execute(ctx context.Context, _ *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Title         string `json:"title"`
		Desc          string `json:"desc"`
		EmphasisTitle string `json:"emphasis_title"`
		EmphasisDesc  string `json:"emphasis_desc"`
		Fields        []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"fields"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return tools.ErrorResult("title is required"), nil
	}
	mainTitle := map[string]string{
		"title": clampRunes(title, cardMaxTitleRunes),
	}
	if desc := strings.TrimSpace(in.Desc); desc != "" {
		mainTitle["desc"] = clampRunes(desc, cardMaxDescRunes)
	}
	card := map[string]any{
		"card_type":  "text_notice",
		"main_title": mainTitle,
	}
	if em := strings.TrimSpace(in.EmphasisTitle); em != "" {
		ec := map[string]string{"title": clampRunes(em, cardMaxTitleRunes)}
		if ed := strings.TrimSpace(in.EmphasisDesc); ed != "" {
			ec["desc"] = clampRunes(ed, cardMaxDescRunes)
		}
		card["emphasis_content"] = ec
	}
	if len(in.Fields) > 0 {
		rows := make([]map[string]string, 0, min(len(in.Fields), 6))
		for i, f := range in.Fields {
			if i >= 6 {
				break
			}
			rows = append(rows, map[string]string{
				"keyname": clampRunes(f.Key, cardMaxFieldKeyRunes),
				"value":   clampRunes(f.Value, cardMaxFieldValRunes),
			})
		}
		card["horizontal_content_list"] = rows
	}
	if rawURL := strings.TrimSpace(in.URL); rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return tools.ErrorResult("url must be a valid http:// or https:// URL"), nil
		}
		card["card_action"] = map[string]any{"type": 1, "url": rawURL}
	}
	if err := t.driver.ws.SendProactive(ctx, t.chatID, t.isGroup, map[string]any{
		"msgtype":       "template_card",
		"template_card": card,
	}); err != nil {
		return tools.ErrorResult(fmt.Sprintf("send wecom card: %v", err)), nil
	}
	return tools.TextResult(fmt.Sprintf("Sent WeCom template card %q.", title)), nil
}

func splitHeadUTF8(s string, maxBytes int) (string, string) {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s, ""
	}
	cut := maxBytes
	splitOnNewline := false
	if nl := strings.LastIndexByte(s[:cut], '\n'); nl > maxBytes/2 {
		cut = nl
		splitOnNewline = true
	} else {
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
	}
	if cut == 0 {
		_, size := utf8.DecodeRuneInString(s)
		if size <= 0 {
			size = 1
		}
		cut = size
	}
	if splitOnNewline && cut < len(s) && s[cut] == '\n' {
		return s[:cut], s[cut+1:]
	}
	return s[:cut], s[cut:]
}
