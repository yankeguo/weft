package wecom

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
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

// WeCom group @mentions commonly terminate with U+2005 (four-per-em space) as well as ASCII spaces.
var leadingAtMentionRe = regexp.MustCompile("^@[^ \t\r\n\f\u00a0\u2005\u3000]+(?:[ \t\r\n\f\u00a0\u2005\u3000]+|$)")

const (
	maxStreamContentBytes    = 20000 // WeCom AI Bot stream.content limit is 20480 UTF-8 bytes
	maxProactiveChunkBytes   = 4000  // Safe UTF-8 chunk size for aibot_send_msg markdown overflow
)

// Driver implements the WeCom AI Bot WebSocket long-connection channel (`type: wecom`).
// It connects outbound to wss://openws.work.weixin.qq.com using bot_id + secret (no public URL
// or webhook needed), supporting DM & group chats, native streaming responses, interactive
// template_card approvals, encrypted media downloads, and chunked WS media uploads.
type Driver struct {
	cfg        *config.ChannelConfig
	ws         *wsClient
	broker     *channel.ApprovalBroker
	httpClient *http.Client

	mu    sync.Mutex
	onMsg func(context.Context, channel.InboundMessage)
}

// New creates a new WeCom AI Bot WebSocket Driver.
func New(cfg *config.ChannelConfig, httpClient *http.Client) *Driver {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	d := &Driver{
		cfg:        cfg,
		broker:     channel.NewApprovalBroker(),
		httpClient: httpClient,
	}
	d.ws = newWSClient(cfg.EffectiveWeComWSURL(), cfg.BotID, cfg.Secret, httpClient, d.handleCallback)
	return d
}

func (d *Driver) Name() string                  { return d.cfg.Name }
func (d *Driver) Config() *config.ChannelConfig { return d.cfg }
func (d *Driver) RegisterHTTP(*http.ServeMux)   {} // Pure outbound WebSocket; no HTTP endpoint required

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
	}
}

func (d *Driver) Start(ctx context.Context, onMessage func(context.Context, channel.InboundMessage)) error {
	d.mu.Lock()
	d.onMsg = onMessage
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
	d.broker.AttachStateStore(st)
}

func (d *Driver) NewResponder(_ context.Context, inbound channel.InboundMessage) (channel.TurnResponder, error) {
	reqID, _ := inbound.DriverContext.(string)
	return &wecomStreamResponder{
		driver:   d,
		inbound:  inbound,
		reqID:    reqID,
		streamID: generateReqID("stream"),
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
		return
	}
	switch ev.Event.EventType {
	case "enter_chat":
		if wm := strings.TrimSpace(d.cfg.WelcomeMessage); wm != "" && reqID != "" {
			_ = d.ws.RespondWelcome(ctx, reqID, wm)
		}

	case "template_card_event":
		taskID := ev.Event.TaskID
		eventKey := ev.Event.EventKey
		if eventKey == "" {
			eventKey = ev.Event.EventKeyAlt
		}
		if ev.Event.TemplateCardEvent != nil {
			if ev.Event.TemplateCardEvent.TaskID != "" {
				taskID = ev.Event.TemplateCardEvent.TaskID
			}
			if ev.Event.TemplateCardEvent.EventKey != "" {
				eventKey = ev.Event.TemplateCardEvent.EventKey
			} else if ev.Event.TemplateCardEvent.EventKeyAlt != "" {
				eventKey = ev.Event.TemplateCardEvent.EventKeyAlt
			}
		}
		operator := ev.From.UserID
		if operator == "" {
			operator = ev.Event.UserID
		}
		if taskID == "" {
			return
		}
		dec, err := channel.ParseApprovalDecision(eventKey)
		if err != nil {
			return
		}
		pending, err := d.broker.Resolve(taskID, dec, operator, d.cfg, true)
		if err != nil {
			return
		}

		label := "✅ 已批准（本次）"
		switch dec {
		case channel.DecisionSession:
			label = "✅ 已批准（本会话始终允许）"
		case channel.DecisionDeny:
			label = "❌ 已拒绝"
		}
		if reqID != "" {
			updatedCard := map[string]any{
				"card_type": "text_notice",
				"main_title": map[string]string{
					"title": "工具执行审批 — " + label,
					"desc":  pending.Request.ToolName,
				},
				"sub_title_text": pending.Request.Summary,
				"horizontal_content_list": []any{
					map[string]string{"keyname": "审批人", "value": operator},
				},
			}
			_ = d.ws.RespondUpdateCard(ctx, reqID, updatedCard)
		}
	}
}

func (d *Driver) processMsgCallback(ctx context.Context, reqID string, rawBody json.RawMessage) {
	var msg callbackMsgBody
	if err := json.Unmarshal(rawBody, &msg); err != nil {
		return
	}
	if msg.From.UserID == "" && msg.ChatID == "" {
		return
	}

	isGroup := strings.EqualFold(msg.ChatType, "group")
	var (
		textParts   []string
		attachments []channel.InboundAttachment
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
			if att, ok := d.downloadEncryptedMedia(dlCtx, "image", msg.Image.URL, msg.Image.AESKey, ""); ok {
				attachments = append(attachments, att)
			}
		}
	case "file":
		if msg.File != nil && msg.File.URL != "" {
			if att, ok := d.downloadEncryptedMedia(dlCtx, "file", msg.File.URL, msg.File.AESKey, msg.File.Filename); ok {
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
					if it.Image != nil && it.Image.URL != "" {
						if att, ok := d.downloadEncryptedMedia(dlCtx, "image", it.Image.URL, it.Image.AESKey, ""); ok {
							attachments = append(attachments, att)
						}
					}
				}
			}
		}
	default:
		return
	}

	text := strings.TrimSpace(strings.Join(textParts, "\n"))
	if isGroup {
		text = strings.TrimSpace(leadingAtMentionRe.ReplaceAllString(text, ""))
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
		return
	}

	chatID := msg.ChatID
	if chatID == "" {
		chatID = msg.From.UserID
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
		SenderID:      msg.From.UserID,
		Text:          text,
		QuotedText:    quotedText,
		Attachments:   attachments,
		ReceivedAt:    time.Now().UTC(),
		DriverContext: reqID,
	})
}

func (d *Driver) downloadEncryptedMedia(ctx context.Context, kind, mediaURL, aesKey, fallbackName string) (channel.InboundAttachment, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return channel.InboundAttachment{}, false
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return channel.InboundAttachment{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return channel.InboundAttachment{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, session.MaxAssetBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > session.MaxAssetBytes {
		return channel.InboundAttachment{}, false
	}
	data := raw
	if strings.TrimSpace(aesKey) != "" {
		dec, err := DecryptMedia(aesKey, raw)
		if err != nil {
			return channel.InboundAttachment{}, false
		}
		data = dec
	}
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
			filename = "image.jpg"
		} else {
			filename = "attachment.bin"
		}
	}
	mimeType := http.DetectContentType(data[:min(len(data), 512)])
	return channel.InboundAttachment{
		Kind:     kind,
		Filename: filename,
		MIMEType: mimeType,
		Data:     data,
	}, true
}

// --- Native Streaming Responder & Interactive Template Card Approver ---

type wecomStreamResponder struct {
	driver   *Driver
	inbound  channel.InboundMessage
	reqID    string
	streamID string

	mu          sync.Mutex
	buf         strings.Builder
	activeTool  string
	thinkingLen int
	lastFlush   time.Time
	finished    bool
}

func (r *wecomStreamResponder) OnThinkingDelta(text string) {
	r.mu.Lock()
	r.thinkingLen += len([]rune(text))
	shouldFlush := r.driver.cfg.Streaming && r.buf.Len() == 0 && time.Since(r.lastFlush) > 500*time.Millisecond
	r.mu.Unlock()
	if shouldFlush {
		r.flushStream(false)
	}
}

func (r *wecomStreamResponder) OnTextDelta(text string) {
	if text == "" {
		return
	}
	r.mu.Lock()
	r.buf.WriteString(text)
	shouldFlush := r.driver.cfg.Streaming && time.Since(r.lastFlush) >= 150*time.Millisecond
	r.mu.Unlock()
	if shouldFlush {
		r.flushStream(false)
	}
}

func (r *wecomStreamResponder) OnToolCallStart(_, _, summary string) {
	r.mu.Lock()
	r.activeTool = summary
	streaming := r.driver.cfg.Streaming
	r.mu.Unlock()
	if streaming {
		r.flushStream(false)
	}
}

func (r *wecomStreamResponder) OnToolCallResult(_, _ string, _ tools.Result) {
	r.mu.Lock()
	r.activeTool = ""
	r.mu.Unlock()
}

func (r *wecomStreamResponder) OnSubagentStart(targetAgent, _ string, _ int) {
	r.mu.Lock()
	r.activeTool = "delegate_agent " + targetAgent
	streaming := r.driver.cfg.Streaming
	r.mu.Unlock()
	if streaming {
		r.flushStream(false)
	}
}

func (r *wecomStreamResponder) OnSubagentEnd(string, error) {
	r.mu.Lock()
	r.activeTool = ""
	r.mu.Unlock()
}

func (r *wecomStreamResponder) OnUsage(llm.Usage) {}
func (r *wecomStreamResponder) OnTurnEnd(string)  {}

func (r *wecomStreamResponder) renderCurrentLocked() string {
	body := r.buf.String()
	if r.activeTool != "" {
		status := fmt.Sprintf("\n\n> ⏳ 正在执行: `%s`", r.activeTool)
		if body == "" {
			return strings.TrimSpace(status)
		}
		return body + status
	}
	if body == "" {
		if r.thinkingLen > 0 {
			return fmt.Sprintf("💭 思考中（已生成 %d 字）…", r.thinkingLen)
		}
		return "思考中…"
	}
	return body
}

func (r *wecomStreamResponder) flushStream(force bool) {
	r.mu.Lock()
	if r.finished || r.reqID == "" {
		r.mu.Unlock()
		return
	}
	if !force && time.Since(r.lastFlush) < 120*time.Millisecond {
		r.mu.Unlock()
		return
	}
	content := truncateUTF8Bytes(r.renderCurrentLocked(), maxStreamContentBytes)
	r.lastFlush = time.Now()
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = r.driver.ws.RespondStream(ctx, r.reqID, r.streamID, content, false)
}

func (r *wecomStreamResponder) Finish(ctx context.Context, finalText string, turnErr error) error {
	r.mu.Lock()
	r.finished = true
	if finalText == "" {
		finalText = r.buf.String()
	}
	reqID := r.reqID
	streamID := r.streamID
	r.mu.Unlock()

	out := strings.TrimSpace(finalText)
	if turnErr != nil {
		if out != "" {
			out += "\n\n"
		}
		out += fmt.Sprintf("⚠️ **执行中断**: %v", turnErr)
	}
	if out == "" {
		out = "（无文本输出）"
	}

	target := proactiveTarget(r.inbound)
	if reqID != "" {
		if len(out) <= maxStreamContentBytes {
			return r.driver.ws.RespondStream(ctx, reqID, streamID, out, true)
		}
		head, rest := splitHeadUTF8(out, maxStreamContentBytes)
		if err := r.driver.ws.RespondStream(ctx, reqID, streamID, head, true); err != nil {
			return err
		}
		for _, chunk := range splitUTF8Chunks(rest, maxProactiveChunkBytes) {
			if err := r.driver.ws.SendProactive(ctx, target, r.inbound.IsGroup, map[string]any{
				"msgtype":  "markdown",
				"markdown": map[string]string{"content": chunk},
			}); err != nil {
				return err
			}
		}
		return nil
	}
	for _, chunk := range splitUTF8Chunks(out, maxProactiveChunkBytes) {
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
			card := map[string]any{
				"card_type": "button_interaction",
				"task_id":   p.ID,
				"main_title": map[string]string{
					"title": "需要确认操作",
					"desc":  p.Request.ToolName,
				},
				"sub_title_text": p.Request.Summary,
				"button_list": []any{
					map[string]any{"text": "同意一次", "style": 1, "key": string(channel.DecisionOnce)},
					map[string]any{"text": "本会话允许", "style": 2, "key": string(channel.DecisionSession)},
					map[string]any{"text": "拒绝", "style": 3, "key": string(channel.DecisionDeny)},
				},
			}
			return r.driver.ws.SendProactive(ctx, targetChat, r.inbound.IsGroup, map[string]any{
				"msgtype":       "template_card",
				"template_card": card,
			})
		},
	}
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
    "url": { "type": "string", "description": "Optional URL opened when clicking the card." }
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
	if strings.TrimSpace(in.Title) == "" {
		return tools.ErrorResult("title is required"), nil
	}
	card := map[string]any{
		"card_type": "text_notice",
		"main_title": map[string]string{
			"title": in.Title,
			"desc":  in.Desc,
		},
	}
	if in.EmphasisTitle != "" {
		card["emphasis_content"] = map[string]string{
			"title": in.EmphasisTitle,
			"desc":  in.EmphasisDesc,
		}
	}
	if len(in.Fields) > 0 {
		rows := make([]map[string]string, 0, min(len(in.Fields), 6))
		for i, f := range in.Fields {
			if i >= 6 {
				break
			}
			rows = append(rows, map[string]string{"keyname": f.Key, "value": f.Value})
		}
		card["horizontal_content_list"] = rows
	}
	if u := strings.TrimSpace(in.URL); u != "" {
		card["card_action"] = map[string]any{"type": 1, "url": u}
	}
	if err := t.driver.ws.SendProactive(ctx, t.chatID, t.isGroup, map[string]any{
		"msgtype":       "template_card",
		"template_card": card,
	}); err != nil {
		return tools.ErrorResult(fmt.Sprintf("send wecom card: %v", err)), nil
	}
	return tools.TextResult(fmt.Sprintf("Sent WeCom template card %q.", in.Title)), nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func splitHeadUTF8(s string, maxBytes int) (string, string) {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s, ""
	}
	cut := maxBytes
	if nl := strings.LastIndexByte(s[:cut], '\n'); nl > maxBytes/2 {
		cut = nl
	} else {
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
	}
	return s[:cut], strings.TrimPrefix(s[cut:], "\n")
}

func splitUTF8Chunks(s string, maxBytes int) []string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return []string{s}
	}
	var out []string
	for len(s) > 0 {
		if len(s) <= maxBytes {
			out = append(out, s)
			break
		}
		head, rest := splitHeadUTF8(s, maxBytes)
		if head == "" {
			head = truncateUTF8Bytes(s, maxBytes)
			rest = s[len(head):]
		}
		out = append(out, head)
		s = rest
	}
	return out
}
