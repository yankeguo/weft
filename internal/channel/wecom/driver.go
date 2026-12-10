package wecom

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

// Driver implements the WeCom (企业微信) self-built app Webhook channel (`type: wecom`).
// Note: WeCom self-built app webhooks only deliver 1-on-1 direct messages and template_card_event
// callbacks; accordingly this driver intentionally omits group-only & unsupported tools
// (such as channel__read_history and channel__react).
type Driver struct {
	cfg    *config.ChannelConfig
	api    *apiClient
	broker *channel.ApprovalBroker

	mu    sync.Mutex
	onMsg func(context.Context, channel.InboundMessage)
}

// New creates a new WeCom self-built app Driver.
func New(cfg *config.ChannelConfig, httpClient *http.Client) *Driver {
	return &Driver{
		cfg:    cfg,
		api:    newAPIClient(cfg.EffectiveWeComBaseURL(), cfg.CorpID, cfg.CorpSecret, cfg.AgentID, httpClient),
		broker: channel.NewApprovalBroker(),
	}
}

func (d *Driver) Name() string                  { return d.cfg.Name }
func (d *Driver) Config() *config.ChannelConfig { return d.cfg }
func (d *Driver) Close() error                  { return nil }

func (d *Driver) Capabilities() channel.Capabilities {
	dialect := "WeCom basic Markdown subset (headings h1-h6, bold, links, inline code, blockquotes, unordered lists; NO tables or fenced code blocks)"
	if d.cfg.EffectiveWeComFormat() == config.WeComFormatText {
		dialect = "Plain text only (no Markdown syntax)"
	}
	return channel.Capabilities{
		Streaming:       false,
		RichCards:       true,
		FileUpload:      true,
		ImageUpload:     true,
		HistoryRead:     false,
		Reactions:       false,
		GroupChats:      false,
		InteractiveCard: true,
		MarkdownDialect: dialect,
		MaxMessageBytes: maxWeComMessageBytes,
	}
}

func (d *Driver) RegisterHTTP(mux *http.ServeMux) {
	mux.HandleFunc(d.cfg.EffectiveWebhookPath(), d.handleWebhook)
}

func (d *Driver) Start(ctx context.Context, onMessage func(context.Context, channel.InboundMessage)) error {
	d.mu.Lock()
	d.onMsg = onMessage
	d.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (d *Driver) OnSessionReset(sessionKey string) {
	d.broker.ClearSession(sessionKey)
}

func (d *Driver) AttachStateStore(st *channel.StateStore) {
	d.broker.AttachStateStore(st)
}

func (d *Driver) NewResponder(_ context.Context, inbound channel.InboundMessage) (channel.TurnResponder, error) {
	return &wecomResponder{
		driver:  d,
		inbound: inbound,
	}, nil
}

// ToolsForTurn exposes ONLY capabilities genuinely supported by WeCom self-built apps:
// channel__send_file, channel__send_image, and WeCom-native channel__wecom_send_card.
func (d *Driver) ToolsForTurn(inbound channel.InboundMessage, _ channel.TurnResponder) []tools.Tool {
	h := &wecomTurnHandles{driver: d, toUser: inbound.SenderID}
	list := channel.BuildCommonTools(channel.CommonToolHandlers{
		FileSender:  h,
		ImageSender: h,
	})
	list = append(list, &wecomSendCardTool{driver: d, toUser: inbound.SenderID})
	return list
}

type encryptedXMLReq struct {
	XMLName xml.Name `xml:"xml"`
	Encrypt string   `xml:"Encrypt"`
}

type decryptedXMLMsg struct {
	XMLName      xml.Name `xml:"xml"`
	ToUserName   string   `xml:"ToUserName"`
	FromUserName string   `xml:"FromUserName"`
	CreateTime   int64    `xml:"CreateTime"`
	MsgType      string   `xml:"MsgType"`
	MsgId        string   `xml:"MsgId"`
	Content      string   `xml:"Content"`
	MediaId      string   `xml:"MediaId"`
	PicUrl       string   `xml:"PicUrl"`
	Event        string   `xml:"Event"`
	EventKey     string   `xml:"EventKey"`
	TaskId       string   `xml:"TaskId"`
	ResponseCode string   `xml:"ResponseCode"`
	AgentID      int64    `xml:"AgentID"`
}

func (d *Driver) handleWebhook(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	msgSig := q.Get("msg_signature")
	timestamp := q.Get("timestamp")
	nonce := q.Get("nonce")

	switch r.Method {
	case http.MethodGet:
		echostr := q.Get("echostr")
		if !VerifySignature(d.cfg.Token, timestamp, nonce, echostr, msgSig) {
			http.Error(w, "invalid signature", http.StatusForbidden)
			return
		}
		plain, err := Decrypt(d.cfg.EncodingAESKey, d.cfg.CorpID, echostr)
		if err != nil {
			http.Error(w, "decrypt failed", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(plain)

	case http.MethodPost:
		rawBody, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			http.Error(w, "read body failed", http.StatusBadRequest)
			return
		}
		var env encryptedXMLReq
		if err := xml.Unmarshal(rawBody, &env); err != nil || env.Encrypt == "" {
			http.Error(w, "invalid XML envelope", http.StatusBadRequest)
			return
		}
		if !VerifySignature(d.cfg.Token, timestamp, nonce, env.Encrypt, msgSig) {
			http.Error(w, "invalid signature", http.StatusForbidden)
			return
		}
		plainXML, err := Decrypt(d.cfg.EncodingAESKey, d.cfg.CorpID, env.Encrypt)
		if err != nil {
			http.Error(w, "decrypt failed", http.StatusBadRequest)
			return
		}

		var msg decryptedXMLMsg
		if err := xml.Unmarshal(plainXML, &msg); err != nil {
			http.Error(w, "invalid inner XML", http.StatusBadRequest)
			return
		}

		// Respond immediately (<5s WeCom requirement) and handle asynchronously.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("success"))

		if msg.MsgType == "event" && msg.Event == "template_card_event" {
			go d.handleTemplateCardEvent(msg)
			return
		}
		go d.processInboundMessage(msg)

	default:
		http.Error(w, "GET or POST required", http.StatusMethodNotAllowed)
	}
}

func (d *Driver) handleTemplateCardEvent(msg decryptedXMLMsg) {
	if msg.TaskId == "" {
		return
	}
	dec, err := channel.ParseApprovalDecision(msg.EventKey)
	if err != nil {
		return
	}
	if _, err := d.broker.Resolve(msg.TaskId, dec, msg.FromUserName, d.cfg, true); err != nil {
		return
	}
	if msg.ResponseCode != "" {
		label := "已同意"
		switch dec {
		case channel.DecisionSession:
			label = "本会话已允许"
		case channel.DecisionDeny:
			label = "已拒绝"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = d.api.UpdateTemplateCard(ctx, msg.FromUserName, msg.ResponseCode, label)
	}
}

func (d *Driver) processInboundMessage(msg decryptedXMLMsg) {
	if msg.FromUserName == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var (
		text        string
		attachments []channel.InboundAttachment
	)
	switch msg.MsgType {
	case "text":
		text = strings.TrimSpace(msg.Content)
	case "image":
		if msg.MediaId != "" {
			if data, fname, ct, err := d.api.DownloadMedia(ctx, msg.MediaId); err == nil && len(data) > 0 {
				if fname == "" {
					fname = msg.MediaId + ".jpg"
				}
				attachments = append(attachments, channel.InboundAttachment{
					Kind:     "image",
					Filename: fname,
					MIMEType: ct,
					Data:     data,
				})
			}
		}
	case "file":
		if msg.MediaId != "" {
			if data, fname, ct, err := d.api.DownloadMedia(ctx, msg.MediaId); err == nil && len(data) > 0 {
				if fname == "" {
					fname = msg.MediaId + ".bin"
				}
				attachments = append(attachments, channel.InboundAttachment{
					Kind:     "file",
					Filename: fname,
					MIMEType: ct,
					Data:     data,
				})
			}
		}
	default:
		return
	}

	if text == "" && len(attachments) == 0 {
		return
	}

	d.mu.Lock()
	cb := d.onMsg
	d.mu.Unlock()
	if cb == nil {
		return
	}

	cb(context.Background(), channel.InboundMessage{
		ChannelName:  d.cfg.Name,
		ChannelType:  config.ChannelTypeWeCom,
		MessageID:    msg.MsgId,
		ChatID:       msg.FromUserName,
		ThreadKey:    msg.FromUserName,
		IsGroup:      false,
		MentionedBot: true,
		SenderID:     msg.FromUserName,
		Text:         text,
		Attachments:  attachments,
		ReceivedAt:   time.Now().UTC(),
	})
}

// wecomResponder buffers deltas and delivers chunked text/markdown on Finish,
// while supporting WeCom button_interaction template_card approvals.
type wecomResponder struct {
	driver  *Driver
	inbound channel.InboundMessage
	mu      sync.Mutex
	buf     strings.Builder
}

func (r *wecomResponder) OnThinkingDelta(string)                        {}
func (r *wecomResponder) OnToolCallStart(string, string, string)        {}
func (r *wecomResponder) OnToolCallResult(string, string, tools.Result) {}
func (r *wecomResponder) OnSubagentStart(string, string, int)           {}
func (r *wecomResponder) OnSubagentEnd(string, error)                   {}
func (r *wecomResponder) OnUsage(llm.Usage)                             {}
func (r *wecomResponder) OnTurnEnd(string)                              {}

func (r *wecomResponder) OnTextDelta(text string) {
	if text == "" {
		return
	}
	r.mu.Lock()
	r.buf.WriteString(text)
	r.mu.Unlock()
}

func (r *wecomResponder) Finish(ctx context.Context, finalText string, turnErr error) error {
	r.mu.Lock()
	if finalText == "" {
		finalText = r.buf.String()
	}
	r.mu.Unlock()

	out := strings.TrimSpace(finalText)
	if turnErr != nil {
		if out != "" {
			out += "\n\n"
		}
		out += fmt.Sprintf("[执行中断] %v", turnErr)
	}
	if out == "" {
		out = "(无文本输出)"
	}

	if r.driver.cfg.EffectiveWeComFormat() == config.WeComFormatText {
		return r.driver.api.SendText(ctx, r.inbound.SenderID, out)
	}
	return r.driver.api.SendMarkdown(ctx, r.inbound.SenderID, out)
}

func (r *wecomResponder) Approver(sessionKey, requesterID string, isGroup bool) tools.Approver {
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
			_, err := r.driver.api.SendTemplateCard(ctx, r.inbound.SenderID, card)
			return err
		},
	}
}

type wecomTurnHandles struct {
	driver *Driver
	toUser string
}

func (h *wecomTurnHandles) SendFile(ctx context.Context, filename string, data []byte, _ string) (string, error) {
	mediaID, err := h.driver.api.UploadMedia(ctx, "file", filename, data)
	if err != nil {
		return "", err
	}
	if err := h.driver.api.SendFile(ctx, h.toUser, mediaID); err != nil {
		return "", err
	}
	return fmt.Sprintf("Uploaded and sent file %s via WeCom (media_id=%s).", filename, mediaID), nil
}

func (h *wecomTurnHandles) SendImage(ctx context.Context, filename string, data []byte, _ string) (string, error) {
	mediaID, err := h.driver.api.UploadMedia(ctx, "image", filename, data)
	if err != nil {
		return "", err
	}
	if err := h.driver.api.SendImage(ctx, h.toUser, mediaID); err != nil {
		return "", err
	}
	return fmt.Sprintf("Uploaded and sent image %s via WeCom (media_id=%s).", filename, mediaID), nil
}

// wecomSendCardTool exposes WeCom's native text_notice template_card format.
type wecomSendCardTool struct {
	driver *Driver
	toUser string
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
	if _, err := t.driver.api.SendTemplateCard(ctx, t.toUser, card); err != nil {
		return tools.ErrorResult(fmt.Sprintf("send wecom card: %v", err)), nil
	}
	return tools.TextResult(fmt.Sprintf("Sent WeCom template card %q.", in.Title)), nil
}
