package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

var mentionPlaceholderRe = regexp.MustCompile(`@_user_\d+\s*`)

// Driver implements the Feishu/Lark channel (`type: feishu`) using WebSocket long
// connections (default) or HTTP webhooks, CardKit v1 streaming cards (with classic
// card PATCH fallback), interactive approval cards, and Feishu-native dynamic tools.
type Driver struct {
	cfg        *config.ChannelConfig
	api        *apiClient
	ws         *wsClient
	broker     *channel.ApprovalBroker
	httpClient *http.Client

	mu    sync.Mutex
	onMsg func(context.Context, channel.InboundMessage)
}

// New creates a new Feishu channel Driver.
func New(cfg *config.ChannelConfig, httpClient *http.Client) *Driver {
	baseURL := cfg.EffectiveFeishuBaseURL()
	d := &Driver{
		cfg:        cfg,
		api:        newAPIClient(baseURL, cfg.AppID, cfg.AppSecret, httpClient),
		broker:     channel.NewApprovalBroker(),
		httpClient: httpClient,
	}
	d.ws = newWSClient(baseURL, cfg.AppID, cfg.AppSecret, httpClient, d.handleWSData)
	return d
}

func (d *Driver) Name() string                  { return d.cfg.Name }
func (d *Driver) Config() *config.ChannelConfig { return d.cfg }

func (d *Driver) Capabilities() channel.Capabilities {
	return channel.Capabilities{
		Streaming:       d.cfg.Streaming,
		RichCards:       true,
		FileUpload:      true,
		ImageUpload:     true,
		HistoryRead:     true,
		Reactions:       true,
		GroupChats:      true,
		InteractiveCard: true,
		MarkdownDialect: "Feishu Card 2.0 Markdown (headings, bold, italic, lists, fenced code blocks, links, compact tables)",
	}
}

func (d *Driver) RegisterHTTP(mux *http.ServeMux) {
	if d.cfg.EffectiveMode() != config.ChannelModeWebhook {
		return
	}
	mux.HandleFunc(d.cfg.EffectiveWebhookPath(), d.handleWebhookHTTP)
}

func (d *Driver) Start(ctx context.Context, onMessage func(context.Context, channel.InboundMessage)) error {
	d.mu.Lock()
	d.onMsg = onMessage
	d.mu.Unlock()

	if d.cfg.EffectiveMode() == config.ChannelModeWebhook {
		<-ctx.Done()
		return nil
	}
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

func (d *Driver) NewResponder(ctx context.Context, inbound channel.InboundMessage) (channel.TurnResponder, error) {
	r := &feishuResponder{
		driver:  d,
		inbound: inbound,
	}
	r.startTurn(ctx)
	return r, nil
}

// ToolsForTurn exposes both common capability tools (send_file, send_image, read_history, react)
// and Feishu-native tools (channel__feishu_send_card, plus channel__feishu_list_members in groups).
func (d *Driver) ToolsForTurn(inbound channel.InboundMessage, _ channel.TurnResponder) []tools.Tool {
	h := &feishuTurnHandles{driver: d, inbound: inbound}
	list := channel.BuildCommonTools(channel.CommonToolHandlers{
		FileSender:       h,
		ImageSender:      h,
		HistoryReader:    h,
		Reactor:          h,
		DefaultMessageID: inbound.MessageID,
	})
	list = append(list, &feishuSendCardTool{driver: d, inbound: inbound})
	if inbound.IsGroup {
		list = append(list, &feishuListMembersTool{driver: d, chatID: inbound.ChatID})
	}
	return list
}

// handleWSData dispatches incoming pbbp2 data frames ("event" or "card").
func (d *Driver) handleWSData(ctx context.Context, msgType string, payload []byte) ([]byte, error) {
	if msgType == "card" {
		return d.handleCardAction(payload)
	}
	// Standard event envelope (schema 2.0).
	var env struct {
		Schema string `json:"schema"`
		Header struct {
			EventID   string `json:"event_id"`
			EventType string `json:"event_type"`
		} `json:"header"`
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return nil, nil
	}
	switch env.Header.EventType {
	case "im.message.receive_v1":
		go d.processMessageEvent(context.Background(), env.Event)
	case "card.action.trigger":
		return d.handleCardAction(payload)
	}
	return nil, nil
}

// handleWebhookHTTP handles optional Feishu HTTP webhook callbacks (URL challenge + events + card actions).
func (d *Driver) handleWebhookHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var raw map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&raw); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if token := strings.TrimSpace(d.cfg.VerifyToken); token != "" {
		got, _ := raw["token"].(string)
		if hdr, ok := raw["header"].(map[string]any); ok && got == "" {
			got, _ = hdr["token"].(string)
		}
		if got != token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	if challenge, ok := raw["challenge"].(string); ok && challenge != "" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"challenge": challenge})
		return
	}
	payload, _ := json.Marshal(raw)
	respData, _ := d.handleWSData(r.Context(), "", payload)
	w.Header().Set("Content-Type", "application/json")
	if len(respData) > 0 {
		_, _ = w.Write(respData)
		return
	}
	_, _ = w.Write([]byte(`{"ok":true}`))
}

type feishuReceiveEvent struct {
	Sender struct {
		SenderID struct {
			OpenID  string `json:"open_id"`
			UserID  string `json:"user_id"`
			UnionID string `json:"union_id"`
		} `json:"sender_id"`
		SenderType string `json:"sender_type"`
	} `json:"sender"`
	Message struct {
		MessageID   string `json:"message_id"`
		RootID      string `json:"root_id"`
		ParentID    string `json:"parent_id"`
		ChatID      string `json:"chat_id"`
		ChatType    string `json:"chat_type"` // "p2p" | "group"
		MessageType string `json:"message_type"`
		Content     string `json:"content"`
		Mentions    []struct {
			Key  string `json:"key"`
			ID   struct {
				OpenID string `json:"open_id"`
			} `json:"id"`
			Name string `json:"name"`
		} `json:"mentions"`
	} `json:"message"`
}

func (d *Driver) processMessageEvent(ctx context.Context, rawEvent json.RawMessage) {
	var ev feishuReceiveEvent
	if err := json.Unmarshal(rawEvent, &ev); err != nil {
		return
	}
	// Ignore messages from bots/apps to prevent self-reply loops.
	if ev.Sender.SenderType != "" && ev.Sender.SenderType != "user" {
		return
	}
	msg := ev.Message
	if msg.MessageID == "" || msg.ChatID == "" {
		return
	}

	isGroup := msg.ChatType != "p2p" && msg.ChatType != ""
	mentionedBot := !isGroup || len(msg.Mentions) > 0

	text := extractFeishuMessageText(msg.MessageType, msg.Content)
	text = strings.TrimSpace(mentionPlaceholderRe.ReplaceAllString(text, ""))

	var attachments []channel.InboundAttachment
	switch msg.MessageType {
	case "image":
		var ic struct {
			ImageKey string `json:"image_key"`
		}
		if json.Unmarshal([]byte(msg.Content), &ic) == nil && ic.ImageKey != "" {
			if data, ct, err := d.api.DownloadResource(ctx, msg.MessageID, ic.ImageKey, "image"); err == nil && len(data) > 0 {
				attachments = append(attachments, channel.InboundAttachment{
					Kind:     "image",
					Filename: ic.ImageKey + ".png",
					MIMEType: ct,
					Data:     data,
				})
			}
		}
	case "file":
		var fc struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(msg.Content), &fc) == nil && fc.FileKey != "" {
			if data, ct, err := d.api.DownloadResource(ctx, msg.MessageID, fc.FileKey, "file"); err == nil && len(data) > 0 {
				fname := fc.FileName
				if fname == "" {
					fname = fc.FileKey + ".bin"
				}
				attachments = append(attachments, channel.InboundAttachment{
					Kind:     "file",
					Filename: fname,
					MIMEType: ct,
					Data:     data,
				})
			}
		}
	case "post":
		for _, imgKey := range extractPostImageKeys(msg.Content) {
			if data, ct, err := d.api.DownloadResource(ctx, msg.MessageID, imgKey, "image"); err == nil && len(data) > 0 {
				attachments = append(attachments, channel.InboundAttachment{
					Kind:     "image",
					Filename: imgKey + ".png",
					MIMEType: ct,
					Data:     data,
				})
			}
		}
	}

	var quotedText string
	if msg.ParentID != "" {
		if q, err := d.api.GetMessage(ctx, msg.ParentID); err == nil {
			quotedText = q
		}
	}

	threadKey := msg.ChatID
	if isGroup && d.cfg.EffectiveSessionScope() == config.ChannelSessionScopeThread {
		if msg.RootID != "" {
			threadKey = msg.ChatID + ":" + msg.RootID
		} else {
			threadKey = msg.ChatID + ":" + msg.MessageID
		}
	}

	senderID := ev.Sender.SenderID.OpenID
	if senderID == "" {
		senderID = ev.Sender.SenderID.UserID
	}

	d.mu.Lock()
	cb := d.onMsg
	d.mu.Unlock()
	if cb == nil {
		return
	}

	cb(ctx, channel.InboundMessage{
		ChannelName:  d.cfg.Name,
		ChannelType:  config.ChannelTypeFeishu,
		MessageID:    msg.MessageID,
		ChatID:       msg.ChatID,
		ThreadKey:    threadKey,
		IsGroup:      isGroup,
		MentionedBot: mentionedBot,
		SenderID:     senderID,
		Text:         text,
		QuotedText:   quotedText,
		Attachments:  attachments,
		ReceivedAt:   time.Now().UTC(),
		DriverContext: feishuMsgAnchor{
			rootID:    msg.RootID,
			parentID:  msg.ParentID,
			messageID: msg.MessageID,
		},
	})
}

type feishuMsgAnchor struct {
	rootID    string
	parentID  string
	messageID string
}

// handleCardAction handles Feishu card.action.trigger button clicks synchronously (<3s)
// to resolve pending tool approvals and return immediate Toast + updated card JSON.
func (d *Driver) handleCardAction(payload []byte) ([]byte, error) {
	var ev struct {
		Event struct {
			Operator struct {
				OpenID string `json:"open_id"`
				UserID string `json:"user_id"`
			} `json:"operator"`
			Action struct {
				Value map[string]any `json:"value"`
			} `json:"action"`
		} `json:"event"`
	}
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, nil
	}
	val := ev.Event.Action.Value
	aprID, _ := val["weft_approval_id"].(string)
	decRaw, _ := val["decision"].(string)
	if aprID == "" {
		return nil, nil
	}

	operator := ev.Event.Operator.OpenID
	if operator == "" {
		operator = ev.Event.Operator.UserID
	}
	dec, err := channel.ParseApprovalDecision(decRaw)
	if err != nil {
		return marshalCardToast("error", "无效的审批操作", ""), nil
	}
	pending, err := d.broker.Resolve(aprID, dec, operator, d.cfg, true)
	if err != nil {
		return marshalCardToast("warning", err.Error(), ""), nil
	}

	label := "✅ 已批准（本次）"
	templateColor := "green"
	switch dec {
	case channel.DecisionSession:
		label = "✅ 已批准（本会话始终允许）"
	case channel.DecisionDeny:
		label = "❌ 已拒绝"
		templateColor = "red"
	}

	updatedCard := buildStaticCard2(
		"工具执行审批 — "+label,
		templateColor,
		fmt.Sprintf("**工具**: `%s`\n**操作**: %s\n**审批人**: `%s`", pending.Request.ToolName, pending.Request.Summary, operator),
	)
	resp := map[string]any{
		"toast": map[string]any{
			"type":    "info",
			"content": label,
		},
		"card": map[string]any{
			"type": "raw",
			"data": updatedCard,
		},
	}
	b, _ := json.Marshal(resp)
	return b, nil
}

func marshalCardToast(kind, msg, _ string) []byte {
	b, _ := json.Marshal(map[string]any{
		"toast": map[string]any{
			"type":    kind,
			"content": msg,
		},
	})
	return b
}

// feishuResponder renders streaming CardKit v1 cards (with automatic classic card fallback),
// live tool status indicators, 👀/✅ reactions, and interactive approval cards.
type feishuResponder struct {
	driver  *Driver
	inbound channel.InboundMessage

	mu           sync.Mutex
	eyesReactID  string
	cardID       string // CardKit v1 card entity ID (non-empty when streaming via CardKit)
	replyMsgID   string // Message ID of the bot's reply card (for PATCH fallback)
	useFallback  bool
	seq          int
	bodyBuf      strings.Builder
	activeTool   string
	thinkingLen  int
	lastFlush    time.Time
	finished     bool
}

const feishuStreamElemID = "weft_md_body"

func (r *feishuResponder) startTurn(ctx context.Context) {
	// Best-effort 👀 reaction to acknowledge receipt immediately.
	if r.inbound.MessageID != "" {
		if rid, err := r.driver.api.AddReaction(ctx, r.inbound.MessageID, "EYES"); err == nil {
			r.mu.Lock()
			r.eyesReactID = rid
			r.mu.Unlock()
		}
	}
	if !r.driver.cfg.Streaming {
		return
	}

	// Attempt CardKit v1 streaming card first; gracefully degrade if app lacks cardkit:card:write.
	initialCard := buildStreamingCard2("思考中…")
	cardID, err := r.driver.api.CreateCardKitEntity(ctx, initialCard)
	if err == nil && cardID != "" {
		contentBytes, _ := json.Marshal(map[string]any{
			"type": "card",
			"data": map[string]string{"card_id": cardID},
		})
		msgID, serr := r.sendOrReply(ctx, "interactive", string(contentBytes))
		if serr == nil {
			r.mu.Lock()
			r.cardID = cardID
			r.replyMsgID = msgID
			r.seq = 1
			r.lastFlush = time.Now()
			r.mu.Unlock()
			return
		}
	}

	// Fallback: send classic interactive card and PATCH-update throttled.
	classic := buildStaticCard2JSON("", "blue", "思考中…")
	if msgID, serr := r.sendOrReply(ctx, "interactive", classic); serr == nil {
		r.mu.Lock()
		r.replyMsgID = msgID
		r.useFallback = true
		r.lastFlush = time.Now()
		r.mu.Unlock()
	}
}

func (r *feishuResponder) sendOrReply(ctx context.Context, msgType, contentJSON string) (string, error) {
	if r.inbound.MessageID != "" {
		inThread := r.inbound.IsGroup && r.driver.cfg.EffectiveSessionScope() == config.ChannelSessionScopeThread
		return r.driver.api.ReplyMessage(ctx, r.inbound.MessageID, msgType, contentJSON, inThread)
	}
	return r.driver.api.SendMessage(ctx, r.inbound.ChatID, msgType, contentJSON)
}

func (r *feishuResponder) OnThinkingDelta(text string) {
	r.mu.Lock()
	r.thinkingLen += len([]rune(text))
	shouldFlush := r.bodyBuf.Len() == 0 && time.Since(r.lastFlush) > 500*time.Millisecond
	r.mu.Unlock()
	if shouldFlush {
		r.flushStream(false)
	}
}

func (r *feishuResponder) OnTextDelta(text string) {
	if text == "" {
		return
	}
	r.mu.Lock()
	r.bodyBuf.WriteString(text)
	minGap := 150 * time.Millisecond
	if r.useFallback {
		minGap = 700 * time.Millisecond
	}
	shouldFlush := time.Since(r.lastFlush) >= minGap
	r.mu.Unlock()
	if shouldFlush {
		r.flushStream(false)
	}
}

func (r *feishuResponder) OnToolCallStart(_, _, summary string) {
	r.mu.Lock()
	r.activeTool = summary
	r.mu.Unlock()
	r.flushStream(false)
}

func (r *feishuResponder) OnToolCallResult(_, _ string, _ tools.Result) {
	r.mu.Lock()
	r.activeTool = ""
	r.mu.Unlock()
}

func (r *feishuResponder) OnSubagentStart(targetAgent, _ string, _ int) {
	r.mu.Lock()
	r.activeTool = "delegate_agent " + targetAgent
	r.mu.Unlock()
	r.flushStream(false)
}

func (r *feishuResponder) OnSubagentEnd(string, error) {
	r.mu.Lock()
	r.activeTool = ""
	r.mu.Unlock()
}

func (r *feishuResponder) OnUsage(llm.Usage)   {}
func (r *feishuResponder) OnTurnEnd(string)    {}

func (r *feishuResponder) renderStreamMarkdownLocked() string {
	body := r.bodyBuf.String()
	if r.activeTool != "" {
		status := fmt.Sprintf("\n\n> ⏳ *正在执行: `%s`*", r.activeTool)
		if body == "" {
			return strings.TrimSpace(status)
		}
		return body + status
	}
	if body == "" {
		if r.thinkingLen > 0 {
			return fmt.Sprintf("💭 *思考中（已生成 %d 字）…*", r.thinkingLen)
		}
		return "思考中…"
	}
	return body
}

func (r *feishuResponder) flushStream(force bool) {
	r.mu.Lock()
	if r.finished || (r.cardID == "" && !r.useFallback) {
		r.mu.Unlock()
		return
	}
	if !force && time.Since(r.lastFlush) < 120*time.Millisecond {
		r.mu.Unlock()
		return
	}
	content := r.renderStreamMarkdownLocked()
	cardID := r.cardID
	msgID := r.replyMsgID
	fallback := r.useFallback
	r.seq++
	seq := r.seq
	r.lastFlush = time.Now()
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if cardID != "" {
		_ = r.driver.api.StreamCardElement(ctx, cardID, feishuStreamElemID, content, seq)
	} else if fallback && msgID != "" {
		_ = r.driver.api.PatchMessage(ctx, msgID, buildStaticCard2JSON("", "blue", content))
	}
}

func (r *feishuResponder) Finish(ctx context.Context, finalText string, turnErr error) error {
	r.mu.Lock()
	r.finished = true
	eyesID := r.eyesReactID
	cardID := r.cardID
	msgID := r.replyMsgID
	fallback := r.useFallback
	if finalText == "" {
		finalText = r.bodyBuf.String()
	}
	r.mu.Unlock()

	// Swap 👀 reaction for ✅ (or leave clean on error).
	if eyesID != "" && r.inbound.MessageID != "" {
		_ = r.driver.api.DeleteReaction(ctx, r.inbound.MessageID, eyesID)
	}
	if turnErr == nil && r.inbound.MessageID != "" {
		_, _ = r.driver.api.AddReaction(ctx, r.inbound.MessageID, "DONE")
	}

	rendered := strings.TrimSpace(finalText)
	if turnErr != nil {
		if rendered != "" {
			rendered += "\n\n"
		}
		rendered += fmt.Sprintf("⚠️ **执行中断**: %v", turnErr)
	}
	if rendered == "" {
		rendered = "（无文本输出）"
	}

	if cardID != "" {
		r.mu.Lock()
		r.seq++
		seq1 := r.seq
		r.seq++
		seq2 := r.seq
		r.mu.Unlock()
		_ = r.driver.api.StreamCardElement(ctx, cardID, feishuStreamElemID, rendered, seq1)
		_ = r.driver.api.UpdateCardSettings(ctx, cardID, `{"config":{"streaming_mode":false}}`, seq2)
		return nil
	}
	if fallback && msgID != "" {
		color := "blue"
		if turnErr != nil {
			color = "orange"
		}
		return r.driver.api.PatchMessage(ctx, msgID, buildStaticCard2JSON("", color, rendered))
	}

	// Non-streaming path (or slash commands where no streaming card was created).
	color := "blue"
	if turnErr != nil {
		color = "orange"
	}
	_, err := r.sendOrReply(ctx, "interactive", buildStaticCard2JSON("", color, rendered))
	return err
}

func (r *feishuResponder) Approver(sessionKey, requesterID string, isGroup bool) tools.Approver {
	return &channel.BrokerApprover{
		Broker:      r.driver.broker,
		SessionKey:  sessionKey,
		RequesterID: requesterID,
		IsGroup:     isGroup,
		Timeout:     r.driver.cfg.EffectiveApprovalTimeout(),
		SendPrompt: func(ctx context.Context, p *channel.PendingApproval) error {
			card := buildApprovalCardJSON(p)
			_, err := r.sendOrReply(ctx, "interactive", card)
			return err
		},
	}
}

// feishuTurnHandles binds common channel tool interfaces to the current Feishu chat/thread.
type feishuTurnHandles struct {
	driver  *Driver
	inbound channel.InboundMessage
}

func (h *feishuTurnHandles) SendFile(ctx context.Context, filename string, data []byte, _ string) (string, error) {
	fileKey, err := h.driver.api.UploadFile(ctx, filename, data)
	if err != nil {
		return "", err
	}
	content, _ := json.Marshal(map[string]string{"file_key": fileKey})
	if _, err := h.driver.api.SendMessage(ctx, h.inbound.ChatID, "file", string(content)); err != nil {
		return "", err
	}
	return fmt.Sprintf("Uploaded and sent file %s to Feishu chat (file_key=%s).", filename, fileKey), nil
}

func (h *feishuTurnHandles) SendImage(ctx context.Context, filename string, data []byte, _ string) (string, error) {
	imgKey, err := h.driver.api.UploadImage(ctx, filename, data)
	if err != nil {
		return "", err
	}
	content, _ := json.Marshal(map[string]string{"image_key": imgKey})
	if _, err := h.driver.api.SendMessage(ctx, h.inbound.ChatID, "image", string(content)); err != nil {
		return "", err
	}
	return fmt.Sprintf("Uploaded and sent image %s to Feishu chat (image_key=%s).", filename, imgKey), nil
}

func (h *feishuTurnHandles) ReadHistory(ctx context.Context, limit int) ([]channel.HistoryMessage, error) {
	return h.driver.api.ListHistory(ctx, "chat", h.inbound.ChatID, limit)
}

func (h *feishuTurnHandles) React(ctx context.Context, messageID, emoji string) error {
	_, err := h.driver.api.AddReaction(ctx, messageID, strings.ToUpper(strings.TrimSpace(emoji)))
	return err
}

// feishuSendCardTool is a Feishu-exclusive dynamic tool for rich structured cards.
type feishuSendCardTool struct {
	driver  *Driver
	inbound channel.InboundMessage
}

func (t *feishuSendCardTool) Name() string { return "channel__feishu_send_card" }
func (t *feishuSendCardTool) Description() string {
	return "Send a structured Feishu interactive card (Card JSON 2.0) with a colored header and rich Markdown body to the current chat."
}
func (t *feishuSendCardTool) Mutating() bool { return false }
func (t *feishuSendCardTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "title": { "type": "string", "description": "Card header title." },
    "color": { "type": "string", "description": "Header template color: blue | green | orange | red | purple | grey (default blue)." },
    "markdown": { "type": "string", "description": "Card body in Feishu Card 2.0 Markdown." }
  },
  "required": ["title", "markdown"]
}`)
}
func (t *feishuSendCardTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Title string `json:"title"`
	}
	_ = json.Unmarshal(args, &in)
	return fmt.Sprintf("channel__feishu_send_card %q", in.Title), ""
}
func (t *feishuSendCardTool) Execute(ctx context.Context, _ *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Title    string `json:"title"`
		Color    string `json:"color"`
		Markdown string `json:"markdown"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Markdown) == "" {
		return tools.ErrorResult("title and markdown are required"), nil
	}
	color := strings.TrimSpace(in.Color)
	if color == "" {
		color = "blue"
	}
	cardJSON := buildStaticCard2JSON(in.Title, color, in.Markdown)
	msgID, err := t.driver.api.SendMessage(ctx, t.inbound.ChatID, "interactive", cardJSON)
	if err != nil {
		return tools.ErrorResult(fmt.Sprintf("send feishu card: %v", err)), nil
	}
	return tools.TextResult(fmt.Sprintf("Sent Feishu card %q (message_id=%s).", in.Title, msgID)), nil
}

// feishuListMembersTool is a Feishu-exclusive dynamic tool registered only in group chats.
type feishuListMembersTool struct {
	driver *Driver
	chatID string
}

func (t *feishuListMembersTool) Name() string { return "channel__feishu_list_members" }
func (t *feishuListMembersTool) Description() string {
	return "List members of the current Feishu group chat (returns open_id and display name)."
}
func (t *feishuListMembersTool) Mutating() bool { return false }
func (t *feishuListMembersTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "limit": { "type": "integer", "description": "Maximum number of members to list (default 50, max 100)." }
  }
}`)
}
func (t *feishuListMembersTool) Summarize(json.RawMessage) (string, string) {
	return "channel__feishu_list_members", ""
}
func (t *feishuListMembersTool) Execute(ctx context.Context, _ *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Limit int `json:"limit"`
	}
	_ = json.Unmarshal(args, &in)
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	members, err := t.driver.api.ListChatMembers(ctx, t.chatID, limit)
	if err != nil {
		return tools.ErrorResult(fmt.Sprintf("list chat members: %v", err)), nil
	}
	if len(members) == 0 {
		return tools.TextResult("(no members returned)"), nil
	}
	var sb strings.Builder
	for _, m := range members {
		fmt.Fprintf(&sb, "- %s (`%s`)\n", m.Name, m.MemberID)
	}
	return tools.TextResult(strings.TrimSpace(sb.String())), nil
}

// --- Feishu Card JSON 2.0 builders & content parsers ---

func buildStreamingCard2(initialMD string) string {
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"streaming_mode": true,
			"update_multi":   true,
			"summary": map[string]string{
				"content": "正在回复…",
			},
		},
		"body": map[string]any{
			"elements": []any{
				map[string]any{
					"tag":        "markdown",
					"element_id": feishuStreamElemID,
					"content":    initialMD,
				},
			},
		},
	}
	b, _ := json.Marshal(card)
	return string(b)
}

func buildStaticCard2(title, templateColor, md string) map[string]any {
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"update_multi": true,
		},
		"body": map[string]any{
			"elements": []any{
				map[string]any{
					"tag":     "markdown",
					"content": md,
				},
			},
		},
	}
	if title != "" {
		card["header"] = map[string]any{
			"template": templateColor,
			"title": map[string]string{
				"tag":     "plain_text",
				"content": title,
			},
		}
	}
	return card
}

func buildStaticCard2JSON(title, templateColor, md string) string {
	b, _ := json.Marshal(buildStaticCard2(title, templateColor, md))
	return string(b)
}

func buildApprovalCardJSON(p *channel.PendingApproval) string {
	var body strings.Builder
	fmt.Fprintf(&body, "**工具**: `%s`\n**操作**: %s", p.Request.ToolName, p.Request.Summary)
	if d := strings.TrimSpace(p.Request.Detail); d != "" {
		runes := []rune(d)
		if len(runes) > 600 {
			d = string(runes[:600]) + "…"
		}
		fmt.Fprintf(&body, "\n\n```\n%s\n```", d)
	}
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"template": "orange",
			"title": map[string]string{
				"tag":     "plain_text",
				"content": "需要确认操作",
			},
		},
		"body": map[string]any{
			"elements": []any{
				map[string]any{"tag": "markdown", "content": body.String()},
				map[string]any{
					"tag": "action",
					"actions": []any{
						map[string]any{
							"tag":  "button",
							"type": "primary",
							"text": map[string]string{"tag": "plain_text", "content": "同意一次"},
							"value": map[string]string{
								"weft_approval_id": p.ID,
								"decision":         string(channel.DecisionOnce),
							},
						},
						map[string]any{
							"tag":  "button",
							"type": "default",
							"text": map[string]string{"tag": "plain_text", "content": "本会话允许"},
							"value": map[string]string{
								"weft_approval_id": p.ID,
								"decision":         string(channel.DecisionSession),
							},
						},
						map[string]any{
							"tag":  "button",
							"type": "danger",
							"text": map[string]string{"tag": "plain_text", "content": "拒绝"},
							"value": map[string]string{
								"weft_approval_id": p.ID,
								"decision":         string(channel.DecisionDeny),
							},
						},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(card)
	return string(b)
}

func extractFeishuMessageText(msgType, contentJSON string) string {
	switch msgType {
	case "text":
		var tc struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(contentJSON), &tc) == nil {
			return strings.TrimSpace(tc.Text)
		}
	case "post":
		var post map[string]any
		if json.Unmarshal([]byte(contentJSON), &post) != nil {
			return ""
		}
		// Post content can be either {"title":...,"content":[[...]]} or localized {"zh_cn":{...}}.
		if _, hasContent := post["content"]; !hasContent {
			for _, v := range post {
				if sub, ok := v.(map[string]any); ok {
					if _, ok2 := sub["content"]; ok2 {
						post = sub
						break
					}
				}
			}
		}
		var lines []string
		if title, _ := post["title"].(string); strings.TrimSpace(title) != "" {
			lines = append(lines, strings.TrimSpace(title))
		}
		if rows, ok := post["content"].([]any); ok {
			for _, row := range rows {
				items, ok := row.([]any)
				if !ok {
					continue
				}
				var line strings.Builder
				for _, it := range items {
					m, ok := it.(map[string]any)
					if !ok {
						continue
					}
					switch m["tag"] {
					case "text", "a":
						if s, _ := m["text"].(string); s != "" {
							line.WriteString(s)
						}
					case "at":
						if s, _ := m["user_name"].(string); s != "" {
							line.WriteString("@" + s)
						}
					}
				}
				if s := strings.TrimSpace(line.String()); s != "" {
					lines = append(lines, s)
				}
			}
		}
		return strings.Join(lines, "\n")
	}
	return ""
}

func extractPostImageKeys(contentJSON string) []string {
	var post map[string]any
	if json.Unmarshal([]byte(contentJSON), &post) != nil {
		return nil
	}
	if _, hasContent := post["content"]; !hasContent {
		for _, v := range post {
			if sub, ok := v.(map[string]any); ok {
				if _, ok2 := sub["content"]; ok2 {
					post = sub
					break
				}
			}
		}
	}
	var keys []string
	if rows, ok := post["content"].([]any); ok {
		for _, row := range rows {
			items, ok := row.([]any)
			if !ok {
				continue
			}
			for _, it := range items {
				if m, ok := it.(map[string]any); ok && m["tag"] == "img" {
					if k, _ := m["image_key"].(string); k != "" {
						keys = append(keys, k)
					}
				}
			}
		}
	}
	return keys
}
