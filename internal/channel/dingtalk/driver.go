package dingtalk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

const (
	maxMarkdownChunkBytes = 3800  // Safe UTF-8 chunk size under DingTalk's ~4000-char Markdown comfort limit
	maxAICardBytes        = 15000 // Safe UTF-8 budget for DingTalk AI Card streaming updates

	maxInboundImages     = 10
	maxInboundTotalBytes = 40 * 1024 * 1024 // 40 MiB aggregate cap per inbound richText message
	inMemDedupTTL        = 15 * time.Minute
	inMemDedupCap        = 4096
	approvalCacheTTL     = 30 * time.Minute
	approvalCacheCap     = 2048

	aiCardFlowProcessing = "1"
	aiCardFlowFinished   = "3"
	aiCardFlowFailed     = "5"
)

var leadingAtMentionRe = regexp.MustCompile("^@[^ \t\r\n\f\u00a0\u2005\u3000]+(?:[ \t\r\n\f\u00a0\u2005\u3000]+|$)")

type dingtalkTurnMeta struct {
	sessionWebhook          string
	sessionWebhookExpiredAt time.Time
	robotCode               string
}

type dingtalkPendingApproval struct {
	approvalID   string
	kind         channel.PendingApprovalKind
	chatID       string // openConversationId (group) or senderID (DM) for tool approvals
	isGroup      bool
	requesterID  string
	approvers    []string // explicit allowed approvers for ApprovalKindAgent
	title        string
	reason       string
	details      string
	toolName     string
	summary      string
	cardTrackIDs map[string]string // targetID -> outTrackId when using native interactive approval cards
	createdAt    time.Time
}

type dingtalkApprovalOutcome struct {
	label     string
	title     string
	reason    string
	requester string
	operator  string
	updatedAt time.Time
}

// Driver implements the DingTalk Stream Mode channel (`type: dingtalk`).
// It connects outbound to DingTalk's Stream gateway using client_id + client_secret (no public
// domain or webhook URL required), supporting DM & group @-mentions, inbound media downloads,
// outbound image/file uploads, optional AI Card streaming, interactive card button approvals
// (when approval_card_template_id is set) and zero-template chat-reply approvals out of the box.
type Driver struct {
	cfg        *config.ChannelConfig
	api        *apiClient
	ws         *wsClient
	broker     *channel.ApprovalBroker
	httpClient *http.Client

	mu               sync.Mutex
	onMsg            func(context.Context, channel.InboundMessage)
	logf             func(format string, args ...any)
	state            *channel.StateStore
	runCtx           context.Context
	seenMsgs         map[string]time.Time
	pendingMeta      map[string]*dingtalkPendingApproval // approvalID -> metadata
	trackToApproval  map[string]string                   // card outTrackId -> approvalID
	approvalOutcomes map[string]dingtalkApprovalOutcome  // approvalID -> resolved outcome
}

// New creates a new DingTalk Stream Mode Driver.
func New(cfg *config.ChannelConfig, httpClient *http.Client) *Driver {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	api := newAPIClient(cfg, httpClient)
	d := &Driver{
		cfg:              cfg,
		api:              api,
		broker:           channel.NewApprovalBroker(),
		httpClient:       httpClient,
		seenMsgs:         make(map[string]time.Time),
		pendingMeta:      make(map[string]*dingtalkPendingApproval),
		trackToApproval:  make(map[string]string),
		approvalOutcomes: make(map[string]dingtalkApprovalOutcome),
	}
	d.ws = newWSClient(cfg.Name, api, httpClient, d.handleBotMessage, d.handleCardCallback)
	return d
}

func (d *Driver) Name() string                  { return d.cfg.Name }
func (d *Driver) Config() *config.ChannelConfig { return d.cfg }
func (d *Driver) RegisterHTTP(*http.ServeMux)   {} // Pure outbound Stream WebSocket; no HTTP endpoint required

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
	hasAICard := d.cfg.Streaming && strings.TrimSpace(d.cfg.CardTemplateID) != ""
	maxBytes := maxMarkdownChunkBytes
	if hasAICard {
		maxBytes = maxAICardBytes
	}
	return channel.Capabilities{
		Streaming:       hasAICard,
		RichCards:       true,
		FileUpload:      true,
		ImageUpload:     true,
		HistoryRead:     false,
		Reactions:       false,
		GroupChats:      true,
		InteractiveCard: strings.TrimSpace(d.cfg.ApprovalCardTemplateID) != "",
		MarkdownDialect: "DingTalk Markdown (headings, bold, italic, lists, links, blockquotes, inline/fenced code blocks)",
		MaxMessageBytes: maxBytes,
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
	meta, _ := inbound.DriverContext.(dingtalkTurnMeta)
	return &dingtalkResponder{
		driver:  d,
		inbound: inbound,
		meta:    meta,
		buf:     channel.NewStreamBuffer(),
	}, nil
}

// ToolsForTurn exposes capabilities natively supported by DingTalk robots:
// channel__send_file, channel__send_image, and channel__dingtalk_send_card.
func (d *Driver) ToolsForTurn(inbound channel.InboundMessage, _ channel.TurnResponder) []tools.Tool {
	meta, _ := inbound.DriverContext.(dingtalkTurnMeta)
	h := &dingtalkTurnHandles{driver: d, inbound: inbound, meta: meta}
	list := channel.BuildCommonTools(channel.CommonToolHandlers{
		FileSender:  h,
		ImageSender: h,
	})
	list = append(list, &dingtalkSendCardTool{driver: d, inbound: inbound, meta: meta})
	return list
}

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

// --- Pending Approval Metadata Helpers ---

func (d *Driver) registerPendingMeta(meta *dingtalkPendingApproval) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneApprovalsLocked()
	d.pendingMeta[meta.approvalID] = meta
	for _, trackID := range meta.cardTrackIDs {
		if trackID != "" {
			d.trackToApproval[trackID] = meta.approvalID
		}
	}
}

func (d *Driver) attachPendingTrackID(approvalID, targetID, trackID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m, ok := d.pendingMeta[approvalID]; ok {
		if m.cardTrackIDs == nil {
			m.cardTrackIDs = make(map[string]string)
		}
		m.cardTrackIDs[targetID] = trackID
	}
	if trackID != "" {
		d.trackToApproval[trackID] = approvalID
	}
}

func (d *Driver) detachPendingTrackID(approvalID, targetID, trackID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m, ok := d.pendingMeta[approvalID]; ok && m.cardTrackIDs != nil {
		if m.cardTrackIDs[targetID] == trackID {
			delete(m.cardTrackIDs, targetID)
		}
	}
	if trackID != "" {
		delete(d.trackToApproval, trackID)
	}
}

func (d *Driver) unregisterPendingMeta(approvalID string) *dingtalkPendingApproval {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := d.pendingMeta[approvalID]
	delete(d.pendingMeta, approvalID)
	return m
}

func (d *Driver) getPendingMeta(approvalID string) *dingtalkPendingApproval {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pendingMeta[approvalID]
}

func (d *Driver) resolveTrackApprovalID(outTrackID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if id, ok := d.trackToApproval[outTrackID]; ok {
		return id
	}
	return outTrackID
}

func (d *Driver) putApprovalOutcome(approvalID string, outcome dingtalkApprovalOutcome) {
	outcome.updatedAt = time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneApprovalsLocked()
	d.approvalOutcomes[approvalID] = outcome
}

func (d *Driver) getApprovalOutcome(approvalID string) (dingtalkApprovalOutcome, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out, ok := d.approvalOutcomes[approvalID]
	return out, ok
}

func (d *Driver) pruneApprovalsLocked() {
	cutoff := time.Now().Add(-approvalCacheTTL)
	if len(d.approvalOutcomes) >= approvalCacheCap {
		for k, v := range d.approvalOutcomes {
			if v.updatedAt.Before(cutoff) {
				delete(d.approvalOutcomes, k)
			}
		}
	}
	if len(d.trackToApproval) >= approvalCacheCap {
		for trackID, approvalID := range d.trackToApproval {
			if _, active := d.pendingMeta[approvalID]; !active {
				if out, ok := d.approvalOutcomes[approvalID]; !ok || out.updatedAt.Before(cutoff) {
					delete(d.trackToApproval, trackID)
				}
			}
		}
	}
}

func (d *Driver) matchingPendingApprovals(senderID, chatID string, isGroup bool) []*dingtalkPendingApproval {
	d.mu.Lock()
	defer d.mu.Unlock()
	var matches []*dingtalkPendingApproval
	for _, m := range d.pendingMeta {
		if m.kind == channel.ApprovalKindAgent {
			if !isGroup && slices.Contains(m.approvers, senderID) {
				matches = append(matches, m)
			}
			continue
		}
		if m.isGroup != isGroup {
			continue
		}
		if isGroup {
			if m.chatID != chatID {
				continue
			}
		} else if m.chatID != chatID && m.requesterID != senderID {
			continue
		}
		if d.cfg.AllowsApprover(senderID, m.requesterID, isGroup) {
			matches = append(matches, m)
		}
	}
	slices.SortFunc(matches, func(a, b *dingtalkPendingApproval) int {
		if a.createdAt.Before(b.createdAt) {
			return -1
		}
		if a.createdAt.After(b.createdAt) {
			return 1
		}
		return strings.Compare(a.approvalID, b.approvalID)
	})
	return matches
}

// --- Inbound Stream Message Handling ---

type botMessagePayload struct {
	MsgID                     string `json:"msgId"`
	CreateAt                  int64  `json:"createAt"`
	ConversationID            string `json:"conversationId"`
	ConversationType          string `json:"conversationType"` // "1" DM, "2" Group
	RobotCode                 string `json:"robotCode"`
	MsgType                   string `json:"msgtype"`
	SenderID                  string `json:"senderId"`
	SenderStaffID             string `json:"senderStaffId"`
	SenderNick                string `json:"senderNick"`
	SenderCorpID              string `json:"senderCorpId"`
	ChatbotUserID             string `json:"chatbotUserId"`
	IsAdmin                   bool   `json:"isAdmin"`
	IsInAtList                bool   `json:"isInAtList"`
	SessionWebhook            string `json:"sessionWebhook"`
	SessionWebhookExpiredTime int64  `json:"sessionWebhookExpiredTime"`
	Text                      *struct {
		Content string `json:"content"`
	} `json:"text"`
	Content json.RawMessage `json:"content"`
}

func (d *Driver) handleBotMessage(_ context.Context, rawData string) {
	var msg botMessagePayload
	if err := json.Unmarshal([]byte(rawData), &msg); err != nil {
		d.log("[channel:%s] dingtalk bot message unmarshal error: %v", d.cfg.Name, err)
		return
	}

	// Prefer senderStaffId (enterprise userId required for proactive DM API & IM_ROBOT cards),
	// falling back to senderId when senderStaffId is absent.
	senderID := strings.TrimSpace(msg.SenderStaffID)
	if senderID == "" {
		senderID = strings.TrimSpace(msg.SenderID)
	}
	if senderID == "" {
		d.log("[channel:%s] dingtalk msg ignored: empty senderStaffId/senderId (msgId=%s)", d.cfg.Name, msg.MsgID)
		return
	}

	isGroup := strings.TrimSpace(msg.ConversationType) == "2"
	chatID := strings.TrimSpace(msg.ConversationID)
	if chatID == "" {
		chatID = senderID
	}

	// Enforce ACL & group_policy BEFORE dedup, approval interception, and media downloads.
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

	if msg.MsgID != "" && !d.markSeenInMem(msg.MsgID) {
		return
	}

	meta := dingtalkTurnMeta{
		sessionWebhook: strings.TrimSpace(msg.SessionWebhook),
		robotCode:      strings.TrimSpace(msg.RobotCode),
	}
	if msg.SessionWebhookExpiredTime > 0 {
		meta.sessionWebhookExpiredAt = time.UnixMilli(msg.SessionWebhookExpiredTime)
	}

	dlCtx, dlCancel := context.WithTimeout(d.baseContext(), 30*time.Second)
	defer dlCancel()

	var (
		textParts      []string
		attachments    []channel.InboundAttachment
		mediaFailed    bool
		totalMediaSize int64
		imageCount     int
	)

	switch strings.TrimSpace(msg.MsgType) {
	case "text":
		if msg.Text != nil && strings.TrimSpace(msg.Text.Content) != "" {
			textParts = append(textParts, strings.TrimSpace(msg.Text.Content))
		}
	case "picture":
		var pic struct {
			DownloadCode        string `json:"downloadCode"`
			PictureDownloadCode string `json:"pictureDownloadCode"`
		}
		if json.Unmarshal(msg.Content, &pic) == nil {
			code := strings.TrimSpace(pic.DownloadCode)
			if code == "" {
				code = strings.TrimSpace(pic.PictureDownloadCode)
			}
			if code != "" {
				att, err := d.downloadAttachment(dlCtx, "image", code, meta.robotCode, "")
				if err != nil {
					d.log("[channel:%s] dingtalk picture download failed (msgId=%s): %v", d.cfg.Name, msg.MsgID, err)
					mediaFailed = true
				} else {
					attachments = append(attachments, att)
				}
			}
		}
	case "file":
		var f struct {
			DownloadCode string `json:"downloadCode"`
			FileName     string `json:"fileName"`
		}
		if json.Unmarshal(msg.Content, &f) == nil && strings.TrimSpace(f.DownloadCode) != "" {
			att, err := d.downloadAttachment(dlCtx, "file", strings.TrimSpace(f.DownloadCode), meta.robotCode, f.FileName)
			if err != nil {
				d.log("[channel:%s] dingtalk file download failed (msgId=%s): %v", d.cfg.Name, msg.MsgID, err)
				mediaFailed = true
			} else {
				attachments = append(attachments, att)
			}
		}
	case "audio":
		var au struct {
			DownloadCode string `json:"downloadCode"`
			Recognition  string `json:"recognition"`
		}
		if json.Unmarshal(msg.Content, &au) == nil {
			if rec := strings.TrimSpace(au.Recognition); rec != "" {
				textParts = append(textParts, rec)
			} else if strings.TrimSpace(au.DownloadCode) != "" {
				att, err := d.downloadAttachment(dlCtx, "file", strings.TrimSpace(au.DownloadCode), meta.robotCode, "audio.amr")
				if err != nil {
					d.log("[channel:%s] dingtalk audio download failed (msgId=%s): %v", d.cfg.Name, msg.MsgID, err)
					mediaFailed = true
				} else {
					attachments = append(attachments, att)
				}
			}
		}
	case "video":
		var vid struct {
			DownloadCode string `json:"downloadCode"`
			VideoType    string `json:"videoType"`
		}
		if json.Unmarshal(msg.Content, &vid) == nil && strings.TrimSpace(vid.DownloadCode) != "" {
			ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(vid.VideoType)), ".")
			if ext == "" {
				ext = "mp4"
			}
			att, err := d.downloadAttachment(dlCtx, "file", strings.TrimSpace(vid.DownloadCode), meta.robotCode, "video."+ext)
			if err != nil {
				d.log("[channel:%s] dingtalk video download failed (msgId=%s): %v", d.cfg.Name, msg.MsgID, err)
				mediaFailed = true
			} else {
				attachments = append(attachments, att)
			}
		}
	case "richText":
		var rt struct {
			RichText []struct {
				Text                string `json:"text"`
				Type                string `json:"type"`
				DownloadCode        string `json:"downloadCode"`
				PictureDownloadCode string `json:"pictureDownloadCode"`
			} `json:"richText"`
		}
		if json.Unmarshal(msg.Content, &rt) == nil {
			for _, it := range rt.RichText {
				if t := strings.TrimSpace(it.Text); t != "" {
					textParts = append(textParts, t)
				}
				code := strings.TrimSpace(it.DownloadCode)
				if code == "" {
					code = strings.TrimSpace(it.PictureDownloadCode)
				}
				if code == "" {
					continue
				}
				if imageCount >= maxInboundImages || totalMediaSize >= maxInboundTotalBytes {
					d.log("[channel:%s] dingtalk richText image skipped: exceeded inbound limit (count=%d, bytes=%d)",
						d.cfg.Name, imageCount, totalMediaSize)
					mediaFailed = true
					continue
				}
				att, err := d.downloadAttachment(dlCtx, "image", code, meta.robotCode, "")
				if err != nil {
					d.log("[channel:%s] dingtalk richText image download failed (msgId=%s): %v", d.cfg.Name, msg.MsgID, err)
					mediaFailed = true
					continue
				}
				if totalMediaSize+int64(len(att.Data)) > maxInboundTotalBytes {
					d.log("[channel:%s] dingtalk richText image dropped: exceeds aggregate 40 MiB cap", d.cfg.Name)
					mediaFailed = true
					continue
				}
				imageCount++
				totalMediaSize += int64(len(att.Data))
				attachments = append(attachments, att)
			}
		}
	default:
		d.log("[channel:%s] dingtalk unsupported msgtype %q ignored (msgId=%s)", d.cfg.Name, msg.MsgType, msg.MsgID)
		return
	}

	text := strings.TrimSpace(strings.Join(textParts, "\n"))
	if isGroup {
		text = stripLeadingAtMention(text)
	}

	// Intercept chat-reply approval responses before dispatching to the agent runtime.
	if len(attachments) == 0 && text != "" {
		if d.tryResolveTextApproval(dlCtx, senderID, chatID, isGroup, text, meta) {
			return
		}
	}

	if text == "" && len(attachments) == 0 {
		if mediaFailed {
			_ = d.sendMarkdownReply(dlCtx, isGroup, senderID, chatID, meta, "附件下载失败",
				"⚠️ 附件下载失败（可能超过 20 MB 限制或下载码已过期），请重新发送。")
		}
		return
	}

	d.mu.Lock()
	cb := d.onMsg
	d.mu.Unlock()
	if cb == nil {
		return
	}

	receivedAt := time.Now().UTC()
	if msg.CreateAt > 0 {
		receivedAt = time.UnixMilli(msg.CreateAt).UTC()
	}

	cb(context.Background(), channel.InboundMessage{
		ChannelName:   d.cfg.Name,
		ChannelType:   config.ChannelTypeDingTalk,
		MessageID:     msg.MsgID,
		ChatID:        chatID,
		ThreadKey:     chatID,
		IsGroup:       isGroup,
		MentionedBot:  true, // DingTalk bots only receive group messages when @-mentioned
		SenderID:      senderID,
		SenderName:    strings.TrimSpace(msg.SenderNick),
		Text:          text,
		Attachments:   attachments,
		ReceivedAt:    receivedAt,
		DriverContext: meta,
	})
}

func (d *Driver) downloadAttachment(ctx context.Context, kind, downloadCode, robotCode, fallbackName string) (channel.InboundAttachment, error) {
	data, contentDisp, err := d.api.DownloadMessageFile(ctx, downloadCode, robotCode)
	if err != nil {
		return channel.InboundAttachment{}, err
	}
	mimeType := http.DetectContentType(data[:min(len(data), 512)])
	filename := strings.TrimSpace(fallbackName)
	if filename == "" && contentDisp != "" {
		if _, params, perr := mime.ParseMediaType(contentDisp); perr == nil && params["filename"] != "" {
			filename = params["filename"]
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

// --- Zero-Template Chat-Reply Approval Resolution ---

func parseTextApprovalCommand(text string) (decision channel.ApprovalDecision, targetID string, explicit bool, ok bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", "", false, false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", "", false, false
	}
	head := strings.ToLower(fields[0])
	switch head {
	case "/approve", "/allow", "/once":
		if len(fields) > 2 {
			return "", "", false, false
		}
		if len(fields) == 2 {
			targetID = strings.TrimSpace(fields[1])
		}
		return channel.DecisionOnce, targetID, true, true
	case "/always", "/session":
		if len(fields) > 2 {
			return "", "", false, false
		}
		if len(fields) == 2 {
			targetID = strings.TrimSpace(fields[1])
		}
		return channel.DecisionSession, targetID, true, true
	case "/deny", "/reject":
		if len(fields) > 2 {
			return "", "", false, false
		}
		if len(fields) == 2 {
			targetID = strings.TrimSpace(fields[1])
		}
		return channel.DecisionDeny, targetID, true, true
	}

	if len(fields) > 1 {
		return "", "", false, false
	}
	switch head {
	case "y", "yes", "同意", "允许", "批准", "允许一次":
		return channel.DecisionOnce, "", false, true
	case "a", "always", "始终允许", "本会话始终允许":
		return channel.DecisionSession, "", false, true
	case "n", "no", "拒绝", "不同意":
		return channel.DecisionDeny, "", false, true
	default:
		return "", "", false, false
	}
}

func (d *Driver) tryResolveTextApproval(ctx context.Context, senderID, chatID string, isGroup bool, text string, meta dingtalkTurnMeta) bool {
	dec, targetID, explicit, ok := parseTextApprovalCommand(text)
	if !ok {
		return false
	}

	if targetID == "" {
		matches := d.matchingPendingApprovals(senderID, chatID, isGroup)
		if len(matches) == 0 {
			if explicit {
				_ = d.sendMarkdownReply(ctx, isGroup, senderID, chatID, meta, "审批状态", "ℹ️ 当前没有待处理的审批请求。")
				return true
			}
			return false
		}
		if len(matches) > 1 {
			var lines []string
			lines = append(lines, "当前有多个待处理的审批请求，请携带审批编号回复：")
			for _, m := range matches {
				desc := m.title
				if desc == "" {
					desc = m.toolName
				}
				lines = append(lines, fmt.Sprintf("- `%s` — %s", m.approvalID, desc))
			}
			lines = append(lines, "\n示例：`/approve <编号>` 或 `/deny <编号>`")
			_ = d.sendMarkdownReply(ctx, isGroup, senderID, chatID, meta, "请选择审批编号", strings.Join(lines, "\n"))
			return true
		}
		targetID = matches[0].approvalID
	}

	pending, err := d.broker.Resolve(targetID, dec, senderID, d.cfg, true)
	if err != nil {
		switch {
		case errors.Is(err, channel.ErrUnauthorizedApprover):
			_ = d.sendMarkdownReply(ctx, isGroup, senderID, chatID, meta, "无审批权限", "⛔ 您无权审批该请求。")
			return true
		case errors.Is(err, channel.ErrApprovalNotFound):
			if explicit {
				_ = d.sendMarkdownReply(ctx, isGroup, senderID, chatID, meta, "审批已结束", "ℹ️ 该审批请求不存在、已处理或已过期。")
				return true
			}
			return false
		default:
			d.log("[channel:%s] dingtalk text approval resolve failed (id=%s, operator=%s): %v", d.cfg.Name, targetID, senderID, err)
			return explicit
		}
	}

	pm := d.unregisterPendingMeta(pending.ID)
	d.recordAndSyncResolvedApproval(ctx, pending, pm, dec, senderID, "")

	var confirm string
	if pending.Kind == channel.ApprovalKindAgent {
		confirm = fmt.Sprintf("**%s**\n\n- 审批项：%s\n- 操作人：`%s`", dec.UserApprovalLabel(), pending.Title, senderID)
	} else {
		confirm = fmt.Sprintf("**%s**\n\n- 工具：`%s`\n- 操作人：`%s`", dec.Label(), pending.Request.ToolName, senderID)
	}
	_ = d.sendMarkdownReply(ctx, isGroup, senderID, chatID, meta, "审批已处理", confirm)
	return true
}

// --- Native Stream Interactive Card Callback Handling ---

type cardCallbackPayload struct {
	Type       string          `json:"type"`
	OutTrackID string          `json:"outTrackId"`
	CorpID     string          `json:"corpId"`
	UserID     string          `json:"userId"`
	Content    json.RawMessage `json:"content"`
}

type cardPrivateDataEnvelope struct {
	CardPrivateData struct {
		ActionIDs []string          `json:"actionIds"`
		Params    map[string]string `json:"params"`
	} `json:"cardPrivateData"`
}

func parseCardCallbackContent(raw json.RawMessage) (actionIDs []string, params map[string]string) {
	if len(raw) == 0 {
		return nil, nil
	}
	var env cardPrivateDataEnvelope
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil && strings.TrimSpace(asStr) != "" {
		_ = json.Unmarshal([]byte(asStr), &env)
	} else {
		_ = json.Unmarshal(raw, &env)
	}
	return env.CardPrivateData.ActionIDs, env.CardPrivateData.Params
}

func extractCardDecision(actionIDs []string, params map[string]string) (channel.ApprovalDecision, error) {
	for _, key := range []string{"decision", "action", "value"} {
		if v := strings.TrimSpace(params[key]); v != "" {
			if dec, err := channel.ParseApprovalDecision(v); err == nil {
				return dec, nil
			}
		}
	}
	for _, id := range actionIDs {
		if dec, err := channel.ParseApprovalDecision(id); err == nil {
			return dec, nil
		}
		lower := strings.ToLower(strings.TrimSpace(id))
		switch {
		case strings.Contains(lower, "session") || strings.Contains(lower, "always"):
			return channel.DecisionSession, nil
		case strings.Contains(lower, "deny") || strings.Contains(lower, "reject"):
			return channel.DecisionDeny, nil
		case strings.Contains(lower, "approve") || strings.Contains(lower, "allow") || strings.Contains(lower, "once"):
			return channel.DecisionOnce, nil
		}
	}
	return "", errors.New("no valid approval decision found in card callback")
}

func (d *Driver) handleCardCallback(ctx context.Context, rawData string) (string, int) {
	var cb cardCallbackPayload
	if err := json.Unmarshal([]byte(rawData), &cb); err != nil {
		d.log("[channel:%s] dingtalk card callback unmarshal error: %v", d.cfg.Name, err)
		return "{}", 200
	}
	outTrackID := strings.TrimSpace(cb.OutTrackID)
	operator := strings.TrimSpace(cb.UserID)
	actionIDs, params := parseCardCallbackContent(cb.Content)

	approvalID := strings.TrimSpace(params["approvalId"])
	if approvalID == "" {
		approvalID = strings.TrimSpace(params["approval_id"])
	}
	if approvalID == "" {
		approvalID = d.resolveTrackApprovalID(outTrackID)
	}
	if approvalID == "" || operator == "" {
		d.log("[channel:%s] dingtalk card callback ignored: missing approvalId or userId (outTrackId=%s)", d.cfg.Name, outTrackID)
		return "{}", 200
	}

	dec, err := extractCardDecision(actionIDs, params)
	if err != nil {
		d.log("[channel:%s] dingtalk card callback invalid decision (outTrackId=%s): %v", d.cfg.Name, outTrackID, err)
		return "{}", 200
	}

	pending, err := d.broker.Resolve(approvalID, dec, operator, d.cfg, true)
	if err != nil {
		if errors.Is(err, channel.ErrApprovalNotFound) {
			if outcome, ok := d.getApprovalOutcome(approvalID); ok {
				return marshalCardCallbackUpdate(outcome.label, outcome.operator), 200
			}
			return marshalCardCallbackUpdate("ℹ️ 该审批请求已处理或已过期", ""), 200
		}
		d.log("[channel:%s] dingtalk card approval resolve failed (id=%s, operator=%s): %v", d.cfg.Name, approvalID, operator, err)
		return "{}", 200
	}

	pm := d.unregisterPendingMeta(pending.ID)
	label := dec.Label()
	if pending.Kind == channel.ApprovalKindAgent {
		label = dec.UserApprovalLabel()
	}
	d.recordAndSyncResolvedApproval(ctx, pending, pm, dec, operator, outTrackID)
	return marshalCardCallbackUpdate(label, operator), 200
}

func marshalCardCallbackUpdate(label, operator string) string {
	resultText := label
	if strings.TrimSpace(operator) != "" {
		resultText = fmt.Sprintf("%s（操作人：%s）", label, operator)
	}
	b, _ := json.Marshal(map[string]any{
		"cardData": map[string]any{
			"cardParamMap": map[string]string{
				"status":     "resolved",
				"resultText": resultText,
				"operator":   operator,
			},
		},
	})
	return string(b)
}

func (d *Driver) recordAndSyncResolvedApproval(
	ctx context.Context,
	pending *channel.PendingApproval,
	pm *dingtalkPendingApproval,
	dec channel.ApprovalDecision,
	operator string,
	clickedTrackID string,
) {
	label := dec.Label()
	title := pending.Request.ToolName
	reason := pending.Request.Summary
	if pending.Kind == channel.ApprovalKindAgent {
		label = dec.UserApprovalLabel()
		title = pending.Title
		reason = pending.Reason
	}
	d.putApprovalOutcome(pending.ID, dingtalkApprovalOutcome{
		label:     label,
		title:     title,
		reason:    reason,
		requester: pending.RequesterID,
		operator:  operator,
	})
	if pm == nil || len(pm.cardTrackIDs) == 0 {
		return
	}
	// Update any sibling interactive cards (e.g. other approval_users or when resolved via text).
	resultText := fmt.Sprintf("%s（操作人：%s）", label, operator)
	updateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for _, trackID := range pm.cardTrackIDs {
		if trackID == "" || trackID == clickedTrackID {
			continue
		}
		if err := d.api.UpdateCard(updateCtx, trackID, map[string]string{
			"status":     "resolved",
			"resultText": resultText,
			"operator":   operator,
		}); err != nil {
			d.log("[channel:%s] dingtalk update sibling approval card failed (track=%s): %v", d.cfg.Name, trackID, err)
		}
	}
}

// --- Outbound Messaging Helpers ---

func (d *Driver) sendMarkdownReply(ctx context.Context, isGroup bool, senderID, chatID string, meta dingtalkTurnMeta, title, text string) error {
	if strings.TrimSpace(title) == "" {
		title = buildMarkdownTitle(text)
	}
	// Prefer sessionWebhook when present and not close to expiry.
	if meta.sessionWebhook != "" && (meta.sessionWebhookExpiredAt.IsZero() || time.Now().Add(30*time.Second).Before(meta.sessionWebhookExpiredAt)) {
		payload := map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]string{
				"title": title,
				"text":  text,
			},
		}
		if err := d.api.SendSessionWebhook(ctx, meta.sessionWebhook, payload); err == nil {
			return nil
		} else {
			d.log("[channel:%s] dingtalk sessionWebhook reply failed (%v); falling back to OpenAPI", d.cfg.Name, err)
		}
	}
	return d.sendMarkdownOpenAPI(ctx, isGroup, senderID, chatID, title, text)
}

func (d *Driver) sendMarkdownOpenAPI(ctx context.Context, isGroup bool, senderID, chatID, title, text string) error {
	if strings.TrimSpace(title) == "" {
		title = buildMarkdownTitle(text)
	}
	msgParam := map[string]string{
		"title": title,
		"text":  text,
	}
	if isGroup {
		return d.api.SendGroup(ctx, chatID, "sampleMarkdown", msgParam)
	}
	return d.api.SendOTO(ctx, []string{senderID}, "sampleMarkdown", msgParam)
}

func (d *Driver) sendMarkdownChunks(ctx context.Context, isGroup bool, senderID, chatID string, meta dingtalkTurnMeta, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	chunks := channel.SplitUTF8Chunks(text, maxMarkdownChunkBytes)
	for i, chunk := range chunks {
		title := buildMarkdownTitle(chunk)
		if len(chunks) > 1 {
			title = fmt.Sprintf("%s (%d/%d)", title, i+1, len(chunks))
		}
		if err := d.sendMarkdownReply(ctx, isGroup, senderID, chatID, meta, title, chunk); err != nil {
			return err
		}
	}
	return nil
}

// --- Turn Responder (Optional AI Card Streaming + Markdown Fallback) ---

type dingtalkResponder struct {
	driver  *Driver
	inbound channel.InboundMessage
	meta    dingtalkTurnMeta
	buf     *channel.StreamBuffer

	sendMu       sync.Mutex
	cardTrackID  string
	cardDisabled bool
}

func (r *dingtalkResponder) aiCardEnabled() bool {
	return r.driver.cfg.Streaming && strings.TrimSpace(r.driver.cfg.CardTemplateID) != ""
}

func (r *dingtalkResponder) cardTargetID() string {
	if r.inbound.IsGroup {
		return r.inbound.ChatID
	}
	return r.inbound.SenderID
}

// OnRunStart implements channel.SessionAwareResponder so AI Cards are created lazily
// only when an actual LLM turn starts (keeping instant slash commands fast and clean).
func (r *dingtalkResponder) OnRunStart(_, _, _, _, _ string) {
	if !r.aiCardEnabled() {
		return
	}
	r.sendMu.Lock()
	defer r.sendMu.Unlock()
	if r.cardTrackID != "" || r.cardDisabled {
		return
	}
	trackID := generateID("card")
	key := r.driver.cfg.EffectiveDingTalkCardTemplateKey()
	ctx, cancel := context.WithTimeout(r.driver.baseContext(), 10*time.Second)
	defer cancel()
	err := r.driver.api.CreateAndDeliverCard(ctx, cardCreateDeliverRequest{
		CardTemplateID: strings.TrimSpace(r.driver.cfg.CardTemplateID),
		OutTrackID:     trackID,
		IsGroup:        r.inbound.IsGroup,
		TargetID:       r.cardTargetID(),
		CardParamMap: map[string]string{
			"config":     `{"autoLayout":true}`,
			"flowStatus": aiCardFlowProcessing,
			key:          "思考中…",
		},
		LastMessageSummary: "AI 正在回复…",
	})
	if err != nil {
		r.cardDisabled = true
		r.driver.log("[channel:%s] dingtalk AI card createAndDeliver failed (%v); falling back to Markdown reply", r.driver.cfg.Name, err)
		return
	}
	r.cardTrackID = trackID
}

func (r *dingtalkResponder) OnThinkingDelta(text string) {
	if r.buf.OnThinkingDelta(text, 500*time.Millisecond) && r.aiCardEnabled() {
		r.flushCard(false)
	}
}

func (r *dingtalkResponder) OnTextDelta(text string) {
	if r.buf.OnTextDelta(text, 300*time.Millisecond) && r.aiCardEnabled() {
		r.flushCard(false)
	}
}

func (r *dingtalkResponder) OnToolCallStart(_, _, summary string) {
	r.buf.OnToolCallStart(summary)
	if r.aiCardEnabled() {
		r.flushCard(true)
	}
}

func (r *dingtalkResponder) OnToolCallResult(_, _ string, _ tools.Result) {
	r.buf.OnToolCallResult()
}

func (r *dingtalkResponder) OnSubagentStart(targetAgent, _ string, _ int) {
	r.buf.OnSubagentStart(targetAgent)
	if r.aiCardEnabled() {
		r.flushCard(true)
	}
}

func (r *dingtalkResponder) OnSubagentEnd(string, error) {
	r.buf.OnSubagentEnd()
}

func (r *dingtalkResponder) OnUsage(llm.Usage) {}
func (r *dingtalkResponder) OnTurnEnd(string)  {}

func (r *dingtalkResponder) flushCard(force bool) {
	r.sendMu.Lock()
	defer r.sendMu.Unlock()
	if r.cardTrackID == "" || r.cardDisabled {
		return
	}
	snap, ok := r.buf.BeginFlush(force, 250*time.Millisecond)
	if !ok {
		return
	}
	content := channel.TruncateUTF8Bytes(snap, maxAICardBytes)
	key := r.driver.cfg.EffectiveDingTalkCardTemplateKey()
	fCtx, cancel := context.WithTimeout(r.driver.baseContext(), 5*time.Second)
	defer cancel()
	if err := r.driver.api.StreamCard(fCtx, r.cardTrackID, key, content, true, false, false); err != nil {
		r.driver.log("[channel:%s] dingtalk AI card stream flush failed: %v", r.driver.cfg.Name, err)
	}
}

func (r *dingtalkResponder) Finish(ctx context.Context, finalText string, turnErr error) error {
	r.sendMu.Lock()
	defer r.sendMu.Unlock()

	merged := r.buf.MarkFinished(finalText)
	out := channel.FormatFinalText(merged, turnErr)

	if r.cardTrackID != "" && !r.cardDisabled {
		key := r.driver.cfg.EffectiveDingTalkCardTemplateKey()
		head, rest := splitHeadUTF8(out, maxAICardBytes)
		isErr := turnErr != nil
		if err := r.driver.api.StreamCard(ctx, r.cardTrackID, key, head, true, true, isErr); err == nil {
			flowStatus := aiCardFlowFinished
			if isErr {
				flowStatus = aiCardFlowFailed
			}
			// Best-effort flowStatus update so custom templates always exit loading state.
			_ = r.driver.api.UpdateCard(ctx, r.cardTrackID, map[string]string{
				"flowStatus": flowStatus,
				key:          head,
			})
			if strings.TrimSpace(rest) != "" {
				return r.driver.sendMarkdownChunks(ctx, r.inbound.IsGroup, r.inbound.SenderID, r.inbound.ChatID, r.meta, rest)
			}
			return nil
		} else {
			r.driver.log("[channel:%s] dingtalk AI card finalize failed (%v); falling back to Markdown reply", r.driver.cfg.Name, err)
		}
	}

	return r.driver.sendMarkdownChunks(ctx, r.inbound.IsGroup, r.inbound.SenderID, r.inbound.ChatID, r.meta, out)
}

// --- Tool Approval & Agent approval_users Support ---

func (r *dingtalkResponder) Approver(sessionKey, requesterID string, isGroup bool) tools.Approver {
	d := r.driver
	tplID := strings.TrimSpace(d.cfg.ApprovalCardTemplateID)
	targetID := r.cardTargetID()

	return &channel.BrokerApprover{
		Broker:      d.broker,
		SessionKey:  sessionKey,
		RequesterID: requesterID,
		IsGroup:     isGroup,
		Timeout:     d.cfg.EffectiveApprovalTimeout(),
		SendPrompt: func(ctx context.Context, p *channel.PendingApproval) error {
			pm := &dingtalkPendingApproval{
				approvalID:  p.ID,
				kind:        channel.ApprovalKindTool,
				chatID:      r.inbound.ChatID,
				isGroup:     isGroup,
				requesterID: requesterID,
				toolName:    p.Request.ToolName,
				summary:     p.Request.Summary,
				createdAt:   p.CreatedAt,
			}
			d.registerPendingMeta(pm)

			if tplID != "" {
				trackID := generateID("apr")
				d.attachPendingTrackID(p.ID, targetID, trackID)
				err := d.api.CreateAndDeliverCard(ctx, cardCreateDeliverRequest{
					CardTemplateID: tplID,
					OutTrackID:     trackID,
					IsGroup:        isGroup,
					TargetID:       targetID,
					CardParamMap: map[string]string{
						"approvalId": p.ID,
						"kind":       string(channel.ApprovalKindTool),
						"title":      "工具执行审批",
						"toolName":   p.Request.ToolName,
						"summary":    p.Request.Summary,
						"detail":     truncateRunes(p.Request.Detail, 1000),
						"requester":  requesterID,
						"oneShot":    fmt.Sprintf("%v", p.Request.OneShot),
						"status":     "pending",
						"resultText": "",
					},
					LastMessageSummary: "工具执行审批：" + p.Request.ToolName,
				})
				if err == nil {
					return nil
				}
				d.detachPendingTrackID(p.ID, targetID, trackID)
				d.log("[channel:%s] dingtalk approval card failed (%v); falling back to Markdown prompt", d.cfg.Name, err)
			}

			md := formatToolApprovalMarkdown(p)
			if err := d.sendMarkdownReply(ctx, isGroup, r.inbound.SenderID, r.inbound.ChatID, r.meta, "工具执行审批", md); err != nil {
				d.unregisterPendingMeta(p.ID)
				return err
			}
			return nil
		},
		OnTimeout: func(ctx context.Context, p *channel.PendingApproval) {
			pm := d.unregisterPendingMeta(p.ID)
			d.finishUnresolvedApproval(ctx, p, pm, "⏰ 审批已超时（未执行）", isGroup, r.inbound.SenderID, r.inbound.ChatID, r.meta)
		},
		OnCancel: func(ctx context.Context, p *channel.PendingApproval) {
			pm := d.unregisterPendingMeta(p.ID)
			d.finishUnresolvedApproval(ctx, p, pm, "🚫 审批已取消（未执行）", isGroup, r.inbound.SenderID, r.inbound.ChatID, r.meta)
		},
	}
}

func (d *Driver) finishUnresolvedApproval(
	ctx context.Context,
	p *channel.PendingApproval,
	pm *dingtalkPendingApproval,
	label string,
	isGroup bool,
	senderID, chatID string,
	meta dingtalkTurnMeta,
) {
	d.putApprovalOutcome(p.ID, dingtalkApprovalOutcome{
		label:     label,
		title:     p.Request.ToolName,
		reason:    p.Request.Summary,
		requester: p.RequesterID,
		operator:  "系统",
	})
	if pm != nil && len(pm.cardTrackIDs) > 0 {
		for _, trackID := range pm.cardTrackIDs {
			if err := d.api.UpdateCard(ctx, trackID, map[string]string{
				"status":     "resolved",
				"resultText": label,
				"operator":   "系统",
			}); err != nil {
				d.log("[channel:%s] dingtalk update unresolved approval card failed (track=%s): %v", d.cfg.Name, trackID, err)
			}
		}
		return
	}
	notice := fmt.Sprintf("**%s**\n\n- 工具：`%s`\n- 审批编号：`%s`", label, p.Request.ToolName, p.ID)
	_ = d.sendMarkdownReply(ctx, isGroup, senderID, chatID, meta, "审批状态更新", notice)
}

// UserApprovalRequester implements channel.UserApprovalCapableResponder so agents with
// approval_users can deliver separate DM approval requests to each configured approver.
func (r *dingtalkResponder) UserApprovalRequester(sessionKey, requesterID string, isGroup bool) tools.UserApprovalRequester {
	return &dingtalkUserApprovalRequester{
		driver:      r.driver,
		sessionKey:  sessionKey,
		requesterID: requesterID,
		isGroup:     isGroup,
	}
}

type dingtalkUserApprovalRequester struct {
	driver      *Driver
	sessionKey  string
	requesterID string
	isGroup     bool
}

type dingtalkApprovalRecipient struct {
	approverID string
	trackID    string
}

func (u *dingtalkUserApprovalRequester) RequestUserApproval(ctx context.Context, req tools.UserApprovalRequest) (tools.UserApprovalResult, error) {
	d := u.driver
	p := d.broker.RegisterUserApproval("", u.sessionKey, u.requesterID, u.isGroup, req)
	if len(p.AllowedApprovers) == 0 {
		d.broker.Cancel(p.ID)
		return tools.UserApprovalResult{}, errors.New("no valid approval_users configured")
	}

	pm := &dingtalkPendingApproval{
		approvalID:   p.ID,
		kind:         channel.ApprovalKindAgent,
		requesterID:  u.requesterID,
		approvers:    slices.Clone(p.AllowedApprovers),
		title:        p.Title,
		reason:       p.Reason,
		details:      p.Details,
		cardTrackIDs: make(map[string]string),
		createdAt:    p.CreatedAt,
	}
	d.registerPendingMeta(pm)

	tplID := strings.TrimSpace(d.cfg.ApprovalCardTemplateID)
	var (
		recipients []dingtalkApprovalRecipient
		sendErrs   []string
	)
	for _, approverID := range p.AllowedApprovers {
		if _, alreadyDone := d.getApprovalOutcome(p.ID); alreadyDone {
			break
		}
		delivered := false
		var trackID string
		if tplID != "" {
			trackID = generateID("uapr")
			d.attachPendingTrackID(p.ID, approverID, trackID)
			err := d.api.CreateAndDeliverCard(ctx, cardCreateDeliverRequest{
				CardTemplateID: tplID,
				OutTrackID:     trackID,
				IsGroup:        false,
				TargetID:       approverID,
				CardParamMap: map[string]string{
					"approvalId": p.ID,
					"kind":       string(channel.ApprovalKindAgent),
					"title":      p.Title,
					"reason":     p.Reason,
					"detail":     truncateRunes(p.Details, 1000),
					"agent":      p.AgentName,
					"requester":  p.RequesterID,
					"oneShot":    "true",
					"status":     "pending",
					"resultText": "",
				},
				LastMessageSummary: "敏感操作审批：" + p.Title,
			})
			if err == nil {
				delivered = true
			} else {
				d.detachPendingTrackID(p.ID, approverID, trackID)
				d.log("[channel:%s] dingtalk user approval card to %s failed (%v); falling back to DM Markdown", d.cfg.Name, approverID, err)
				trackID = ""
			}
		}
		if !delivered {
			md := formatUserApprovalMarkdown(p)
			if err := d.sendMarkdownOpenAPI(ctx, false, approverID, "", "敏感操作审批", md); err != nil {
				d.log("[channel:%s] dingtalk send user approval DM to %s failed: %v", d.cfg.Name, approverID, err)
				sendErrs = append(sendErrs, fmt.Sprintf("%s: %v", approverID, err))
				continue
			}
		}
		recipients = append(recipients, dingtalkApprovalRecipient{approverID: approverID, trackID: trackID})
	}
	if len(recipients) == 0 {
		d.unregisterPendingMeta(p.ID)
		d.broker.Cancel(p.ID)
		return tools.UserApprovalResult{}, fmt.Errorf("failed to deliver approval request to any approval_users (%s)", strings.Join(sendErrs, "; "))
	}

	decision, operatorID, err := d.broker.Wait(ctx, p, d.cfg.EffectiveApprovalTimeout())
	if err != nil {
		d.unregisterPendingMeta(p.ID)
		label := "🚫 已取消"
		if errors.Is(err, channel.ErrApprovalTimeout) {
			label = "⏰ 已超时"
		}
		d.putApprovalOutcome(p.ID, dingtalkApprovalOutcome{
			label:     label,
			title:     p.Title,
			reason:    p.Reason,
			requester: p.RequesterID,
			operator:  "系统",
		})
		cbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		for _, rec := range recipients {
			if rec.trackID != "" {
				_ = d.api.UpdateCard(cbCtx, rec.trackID, map[string]string{
					"status":     "resolved",
					"resultText": label,
					"operator":   "系统",
				})
			} else {
				notice := fmt.Sprintf("**%s**\n\n- 审批项：%s\n- 审批编号：`%s`", label, p.Title, p.ID)
				_ = d.sendMarkdownOpenAPI(cbCtx, false, rec.approverID, "", "审批状态更新", notice)
			}
		}
		cancel()
		if errors.Is(err, channel.ErrApprovalTimeout) {
			return tools.UserApprovalResult{Approved: false, Reason: "timed out"}, tools.ErrApprovalTimeout
		}
		return tools.UserApprovalResult{}, err
	}

	// Notify any sibling DM Markdown approvers who didn't receive an interactive card update.
	label := decision.UserApprovalLabel()
	cbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	for _, rec := range recipients {
		if rec.approverID == operatorID || rec.trackID != "" {
			continue
		}
		notice := fmt.Sprintf("**%s**\n\n- 审批项：%s\n- 审批人：`%s`\n- 审批编号：`%s`", label, p.Title, operatorID, p.ID)
		if serr := d.sendMarkdownOpenAPI(cbCtx, false, rec.approverID, "", "审批已处理", notice); serr != nil {
			d.log("[channel:%s] dingtalk sibling user approval notice to %s failed: %v", d.cfg.Name, rec.approverID, serr)
		}
	}
	cancel()

	return tools.UserApprovalResult{
		Approved:   decision == channel.DecisionOnce || decision == channel.DecisionSession,
		ApproverID: operatorID,
		Reason:     label,
	}, nil
}

// --- Dynamic Channel Tools (Upload Media & Send Card) ---

type dingtalkTurnHandles struct {
	driver  *Driver
	inbound channel.InboundMessage
	meta    dingtalkTurnMeta
}

func (h *dingtalkTurnHandles) SendFile(ctx context.Context, filename string, data []byte, _ string) (string, error) {
	mediaID, err := h.driver.api.UploadMedia(ctx, "file", filename, data)
	if err != nil {
		return "", err
	}
	fileType := strings.TrimPrefix(strings.ToLower(path.Ext(filename)), ".")
	if fileType == "" {
		fileType = "bin"
	}
	msgParam := map[string]string{
		"mediaId":  mediaID,
		"fileName": filename,
		"fileType": fileType,
	}
	if h.inbound.IsGroup {
		if err := h.driver.api.SendGroup(ctx, h.inbound.ChatID, "sampleFile", msgParam); err != nil {
			return "", err
		}
	} else {
		if err := h.driver.api.SendOTO(ctx, []string{h.inbound.SenderID}, "sampleFile", msgParam); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("Uploaded and sent file %s to DingTalk chat (media_id=%s).", filename, mediaID), nil
}

func (h *dingtalkTurnHandles) SendImage(ctx context.Context, filename string, data []byte, _ string) (string, error) {
	mediaID, err := h.driver.api.UploadMedia(ctx, "image", filename, data)
	if err != nil {
		return "", err
	}
	msgParam := map[string]string{
		"photoURL": mediaID,
	}
	if h.inbound.IsGroup {
		if err := h.driver.api.SendGroup(ctx, h.inbound.ChatID, "sampleImageMsg", msgParam); err != nil {
			return "", err
		}
	} else {
		if err := h.driver.api.SendOTO(ctx, []string{h.inbound.SenderID}, "sampleImageMsg", msgParam); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("Uploaded and sent image %s to DingTalk chat (media_id=%s).", filename, mediaID), nil
}

type dingtalkSendCardTool struct {
	driver  *Driver
	inbound channel.InboundMessage
	meta    dingtalkTurnMeta
}

func (t *dingtalkSendCardTool) Name() string { return "channel__dingtalk_send_card" }
func (t *dingtalkSendCardTool) Description() string {
	return "Send a structured DingTalk Markdown card or single-button ActionCard to the current chat."
}
func (t *dingtalkSendCardTool) Mutating() bool { return false }
func (t *dingtalkSendCardTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "title": { "type": "string", "description": "Card title shown in chat preview and header." },
    "markdown": { "type": "string", "description": "Card body in DingTalk Markdown." },
    "button_title": { "type": "string", "description": "Optional action button label (requires button_url)." },
    "button_url": { "type": "string", "description": "Optional http(s) URL opened when the button is clicked." }
  },
  "required": ["title", "markdown"]
}`)
}
func (t *dingtalkSendCardTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Title string `json:"title"`
	}
	_ = json.Unmarshal(args, &in)
	return fmt.Sprintf("channel__dingtalk_send_card %q", in.Title), ""
}
func (t *dingtalkSendCardTool) Execute(ctx context.Context, _ *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Title       string `json:"title"`
		Markdown    string `json:"markdown"`
		ButtonTitle string `json:"button_title"`
		ButtonURL   string `json:"button_url"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	title := strings.TrimSpace(in.Title)
	body := strings.TrimSpace(in.Markdown)
	if title == "" || body == "" {
		return tools.ErrorResult("title and markdown are required"), nil
	}
	btnTitle := strings.TrimSpace(in.ButtonTitle)
	btnURL := strings.TrimSpace(in.ButtonURL)
	if btnTitle != "" || btnURL != "" {
		if btnTitle == "" || btnURL == "" {
			return tools.ErrorResult("button_title and button_url must both be provided together"), nil
		}
		u, err := url.Parse(btnURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return tools.ErrorResult("button_url must be a valid http(s) URL"), nil
		}
		param := map[string]string{
			"title":       title,
			"text":        channel.TruncateUTF8Bytes(body, maxMarkdownChunkBytes),
			"singleTitle": btnTitle,
			"singleURL":   btnURL,
		}
		var errSend error
		if t.inbound.IsGroup {
			errSend = t.driver.api.SendGroup(ctx, t.inbound.ChatID, "sampleActionCard", param)
		} else {
			errSend = t.driver.api.SendOTO(ctx, []string{t.inbound.SenderID}, "sampleActionCard", param)
		}
		if errSend != nil {
			return tools.ErrorResult(fmt.Sprintf("send dingtalk actionCard: %v", errSend)), nil
		}
		return tools.TextResult(fmt.Sprintf("Sent DingTalk ActionCard %q to chat.", title)), nil
	}

	if err := t.driver.sendMarkdownReply(ctx, t.inbound.IsGroup, t.inbound.SenderID, t.inbound.ChatID, t.meta, title, channel.TruncateUTF8Bytes(body, maxMarkdownChunkBytes)); err != nil {
		return tools.ErrorResult(fmt.Sprintf("send dingtalk card: %v", err)), nil
	}
	return tools.TextResult(fmt.Sprintf("Sent DingTalk Markdown card %q to chat.", title)), nil
}

// --- Formatting & Parsing Helpers ---

func formatToolApprovalMarkdown(p *channel.PendingApproval) string {
	var sb strings.Builder
	sb.WriteString("#### 🔐 工具执行审批\n\n")
	fmt.Fprintf(&sb, "- **工具**：`%s`\n", p.Request.ToolName)
	if s := strings.TrimSpace(p.Request.Summary); s != "" {
		fmt.Fprintf(&sb, "- **操作**：%s\n", s)
	}
	fmt.Fprintf(&sb, "- **发起人**：`%s`\n", p.RequesterID)
	fmt.Fprintf(&sb, "- **审批编号**：`%s`\n", p.ID)
	if d := strings.TrimSpace(p.Request.Detail); d != "" {
		fmt.Fprintf(&sb, "\n> %s\n", strings.ReplaceAll(truncateRunes(d, 500), "\n", "\n> "))
	}
	if p.Request.OneShot {
		fmt.Fprintf(&sb, "\n请回复 `y`（允许）或 `n`（拒绝），或使用 `/approve %s` / `/deny %s`。", p.ID, p.ID)
	} else {
		fmt.Fprintf(&sb, "\n请回复 `y`（允许一次）、`a`（本会话始终允许）或 `n`（拒绝），或使用 `/approve %s` / `/always %s` / `/deny %s`。", p.ID, p.ID, p.ID)
	}
	return sb.String()
}

func formatUserApprovalMarkdown(p *channel.PendingApproval) string {
	var sb strings.Builder
	sb.WriteString("#### 🔐 敏感操作审批请求\n\n")
	if p.Title != "" {
		fmt.Fprintf(&sb, "- **审批项**：%s\n", p.Title)
	}
	if p.AgentName != "" {
		fmt.Fprintf(&sb, "- **Agent**：`%s`\n", p.AgentName)
	}
	if p.RequesterID != "" {
		fmt.Fprintf(&sb, "- **发起人**：`%s`\n", p.RequesterID)
	}
	if p.Reason != "" {
		fmt.Fprintf(&sb, "- **原因**：%s\n", p.Reason)
	}
	fmt.Fprintf(&sb, "- **审批编号**：`%s`\n", p.ID)
	if p.Details != "" {
		fmt.Fprintf(&sb, "\n> %s\n", strings.ReplaceAll(truncateRunes(p.Details, 600), "\n", "\n> "))
	}
	fmt.Fprintf(&sb, "\n请直接回复 `同意` / `拒绝`（或 `y` / `n`），或使用 `/approve %s` / `/deny %s`。", p.ID, p.ID)
	return sb.String()
}

func buildMarkdownTitle(md string) string {
	for _, line := range strings.Split(md, "\n") {
		s := strings.TrimSpace(line)
		s = strings.TrimLeft(s, "#>* -")
		s = strings.TrimSpace(s)
		if s != "" {
			return truncateRunes(s, 40)
		}
	}
	return "AI 回复"
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func splitHeadUTF8(s string, maxBytes int) (head, rest string) {
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s, ""
	}
	cut := channel.TruncateUTF8Bytes(s, maxBytes)
	if idx := strings.LastIndex(cut, "\n"); idx > maxBytes/2 {
		cut = s[:idx]
	}
	return cut, strings.TrimLeft(s[len(cut):], "\n")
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
	return strings.TrimSpace(leadingAtMentionRe.ReplaceAllString(text, ""))
}
