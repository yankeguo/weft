package feishu

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

const (
	// feishuMaxCardBodyBytes leaves comfortable headroom for Card JSON 2.0 wrapper,
	// header, and JSON escaping under Feishu's hard 30 KB interactive card limit.
	feishuMaxCardBodyBytes = 24000

	feishuStreamElemID = "weft_md_body"

	maxEventDedupEntries    = 4096
	eventDedupTTL           = 10 * time.Minute
	maxCardCacheEntries     = 1024
	cardCacheTTL            = 10 * time.Minute
	maxMessageWorkers       = 64
	maxPostImages           = 10
	maxInboundTotalBytes    = 40 << 20 // 40 MiB total per inbound message
	botInfoNegativeCacheTTL = 30 * time.Second
)

var (
	mentionPlaceholderRe = regexp.MustCompile(`@_user_\d+\s*`)
	validCardColors      = map[string]bool{
		"blue":      true,
		"wathet":    true,
		"turquoise": true,
		"green":     true,
		"yellow":    true,
		"orange":    true,
		"red":       true,
		"carmine":   true,
		"violet":    true,
		"purple":    true,
		"indigo":    true,
		"grey":      true,
		"default":   true,
	}
)

type cachedCardResp struct {
	data      []byte
	updatedAt time.Time
}

type feishuThreadMeta struct {
	threadID string
}

type sentApprovalCard struct {
	approverID string
	messageID  string
}

type feishuUserApprovalState struct {
	cards        []sentApprovalCard
	resolvedCard string
	resolvedBy   string
}

// Driver implements the Feishu/Lark channel (`type: feishu`) using WebSocket long
// connections (default) or HTTP webhooks, CardKit v1 streaming cards (with classic
// card PATCH fallback), Card JSON 2.0 interactive approval cards, and Feishu-native tools.
type Driver struct {
	cfg        *config.ChannelConfig
	api        *apiClient
	ws         *wsClient
	broker     *channel.ApprovalBroker
	httpClient *http.Client

	mu             sync.Mutex
	onMsg          func(context.Context, channel.InboundMessage)
	runCtx         context.Context
	runCancel      context.CancelFunc
	closing        bool
	eventDedup     map[string]time.Time
	cardEventCache map[string]cachedCardResp // event_id -> idempotent callback response
	approvalCache  map[string]cachedCardResp // approval_id -> finalized callback response
	userApprovals  map[string]*feishuUserApprovalState // approval_id -> sent DM cards to approval_users

	logMu sync.Mutex
	logf  func(format string, args ...any)

	botMu            sync.Mutex
	botOpenID        string
	botFetchFailedAt time.Time

	procSem chan struct{}
	wg      sync.WaitGroup
}

// New creates a new Feishu channel Driver.
func New(cfg *config.ChannelConfig, httpClient *http.Client) *Driver {
	baseURL := cfg.EffectiveFeishuBaseURL()
	d := &Driver{
		cfg:            cfg,
		api:            newAPIClient(baseURL, cfg.AppID, cfg.AppSecret, httpClient),
		broker:         channel.NewApprovalBroker(),
		httpClient:     httpClient,
		eventDedup:     make(map[string]time.Time),
		cardEventCache: make(map[string]cachedCardResp),
		approvalCache:  make(map[string]cachedCardResp),
		userApprovals:  make(map[string]*feishuUserApprovalState),
		procSem:        make(chan struct{}, maxMessageWorkers),
	}
	d.ws = newWSClient(cfg.Name, baseURL, cfg.AppID, cfg.AppSecret, httpClient, d.handleWSData)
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
		MaxMessageBytes: feishuMaxCardBodyBytes,
	}
}

// SetLogger implements channel.LoggerAware so operational diagnostics flow through Runtime's logger.
func (d *Driver) SetLogger(logf func(format string, args ...any)) {
	d.logMu.Lock()
	d.logf = logf
	d.logMu.Unlock()
	if d.ws != nil {
		d.ws.setLogger(logf)
	}
}

func (d *Driver) log(format string, args ...any) {
	d.logMu.Lock()
	fn := d.logf
	d.logMu.Unlock()
	if fn != nil {
		fn(format, args...)
	}
}

func (d *Driver) recoverPanic(where string) {
	if r := recover(); r != nil {
		d.log("[channel:%s] recovered panic in %s: %v", d.cfg.Name, where, r)
	}
}

func (d *Driver) RegisterHTTP(mux *http.ServeMux) {
	if d.cfg.EffectiveMode() != config.ChannelModeWebhook {
		return
	}
	mux.HandleFunc(d.cfg.EffectiveWebhookPath(), d.handleWebhookHTTP)
}

func (d *Driver) Start(ctx context.Context, onMessage func(context.Context, channel.InboundMessage)) error {
	runCtx, runCancel := context.WithCancel(ctx)
	d.mu.Lock()
	d.onMsg = onMessage
	d.runCtx = runCtx
	d.runCancel = runCancel
	d.closing = false
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		d.closing = true
		d.mu.Unlock()
		runCancel()
		d.wg.Wait()
	}()

	if d.cfg.EffectiveMode() == config.ChannelModeWebhook {
		if strings.TrimSpace(d.cfg.VerifyToken) == "" && strings.TrimSpace(d.cfg.EncryptKey) == "" {
			d.log("[channel:%s] WARNING: feishu webhook mode has neither verify_token nor encrypt_key configured", d.cfg.Name)
		}
		<-runCtx.Done()
		return nil
	}
	return d.ws.Run(runCtx)
}

func (d *Driver) Close() error {
	d.mu.Lock()
	d.closing = true
	cancel := d.runCancel
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var err error
	if d.ws != nil {
		err = d.ws.Close()
	}
	if d.api != nil {
		d.api.Close()
	}
	d.wg.Wait()
	return err
}

func (d *Driver) OnSessionReset(sessionKey string) {
	d.broker.ClearSession(sessionKey)
}

func (d *Driver) AttachStateStore(st *channel.StateStore) {
	d.broker.AttachStateStore(st)
}

// NewResponder returns a lazy TurnResponder; streaming cards and reactions are deferred
// until OnRunStart or the first streaming/tool event so slash commands send one clean card.
func (d *Driver) NewResponder(ctx context.Context, inbound channel.InboundMessage) (channel.TurnResponder, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return &feishuResponder{
		driver:       d,
		inbound:      inbound,
		turnCtx:      ctx,
		stream:       channel.NewStreamBuffer(),
		approvalMsgs: make(map[string]string),
	}, nil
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

func (d *Driver) getBotOpenID(ctx context.Context) string {
	d.botMu.Lock()
	if d.botOpenID != "" {
		id := d.botOpenID
		d.botMu.Unlock()
		return id
	}
	if !d.botFetchFailedAt.IsZero() && time.Since(d.botFetchFailedAt) < botInfoNegativeCacheTTL {
		d.botMu.Unlock()
		return ""
	}
	d.botMu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	id, err := d.api.GetBotInfo(fetchCtx)

	d.botMu.Lock()
	defer d.botMu.Unlock()
	if err == nil && id != "" {
		d.botOpenID = id
		d.botFetchFailedAt = time.Time{}
		return id
	}
	if d.botOpenID != "" {
		return d.botOpenID
	}
	d.botFetchFailedAt = time.Now()
	if err != nil {
		d.log("[channel:%s] fetch bot open_id failed (falling back to mention heuristic): %v", d.cfg.Name, err)
	}
	return ""
}

func (d *Driver) markEventSeen(eventID string) bool {
	if eventID == "" {
		return true
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if ts, ok := d.eventDedup[eventID]; ok && now.Sub(ts) < eventDedupTTL {
		return false
	}
	if len(d.eventDedup) >= maxEventDedupEntries {
		cutoff := now.Add(-eventDedupTTL)
		for k, ts := range d.eventDedup {
			if ts.Before(cutoff) {
				delete(d.eventDedup, k)
			}
		}
		if len(d.eventDedup) >= maxEventDedupEntries {
			var oldestKey string
			var oldestTS time.Time
			for k, ts := range d.eventDedup {
				if oldestKey == "" || ts.Before(oldestTS) {
					oldestKey = k
					oldestTS = ts
				}
			}
			if oldestKey != "" {
				delete(d.eventDedup, oldestKey)
			}
		}
	}
	d.eventDedup[eventID] = now
	return true
}

func (d *Driver) getCachedCardEvent(eventID string) ([]byte, bool) {
	if eventID == "" {
		return nil, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.cardEventCache[eventID]
	if !ok || time.Since(entry.updatedAt) >= cardCacheTTL {
		return nil, false
	}
	return append([]byte(nil), entry.data...), true
}

func (d *Driver) putCachedCardEvent(eventID string, data []byte) {
	if eventID == "" || len(data) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	pruneCardCacheLocked(d.cardEventCache)
	d.cardEventCache[eventID] = cachedCardResp{
		data:      append([]byte(nil), data...),
		updatedAt: time.Now(),
	}
}

func (d *Driver) getCachedApprovalOutcome(aprID string) ([]byte, bool) {
	if aprID == "" {
		return nil, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.approvalCache[aprID]
	if !ok || time.Since(entry.updatedAt) >= cardCacheTTL {
		return nil, false
	}
	return append([]byte(nil), entry.data...), true
}

func (d *Driver) putCachedApprovalOutcome(aprID string, data []byte) {
	if aprID == "" || len(data) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	pruneCardCacheLocked(d.approvalCache)
	d.approvalCache[aprID] = cachedCardResp{
		data:      append([]byte(nil), data...),
		updatedAt: time.Now(),
	}
}

func pruneCardCacheLocked(cache map[string]cachedCardResp) {
	if len(cache) < maxCardCacheEntries {
		return
	}
	cutoff := time.Now().Add(-cardCacheTTL)
	for k, v := range cache {
		if v.updatedAt.Before(cutoff) {
			delete(cache, k)
		}
	}
	if len(cache) >= maxCardCacheEntries {
		var oldestKey string
		var oldestTS time.Time
		for k, v := range cache {
			if oldestKey == "" || v.updatedAt.Before(oldestTS) {
				oldestKey = k
				oldestTS = v.updatedAt
			}
		}
		if oldestKey != "" {
			delete(cache, oldestKey)
		}
	}
}

func (d *Driver) dispatchMessageEvent(rawEvent json.RawMessage) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return
	}
	ctx := d.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	d.wg.Add(1)
	d.mu.Unlock()

	eventCopy := append(json.RawMessage(nil), rawEvent...)
	go func() {
		defer d.wg.Done()
		defer d.recoverPanic("processMessageEvent")
		select {
		case d.procSem <- struct{}{}:
			defer func() { <-d.procSem }()
		case <-ctx.Done():
			return
		}
		d.processMessageEvent(ctx, eventCopy)
	}()
}

// handleWSData dispatches incoming pbbp2 data frames ("event" or "card") and webhook events.
func (d *Driver) handleWSData(ctx context.Context, msgType string, payload []byte) ([]byte, error) {
	var env struct {
		Schema string `json:"schema"`
		Header struct {
			EventID   string `json:"event_id"`
			EventType string `json:"event_type"`
		} `json:"header"`
		Event json.RawMessage `json:"event"`
	}
	_ = json.Unmarshal(payload, &env)

	if msgType == "card" || env.Header.EventType == "card.action.trigger" {
		return d.handleCardAction(env.Header.EventID, payload)
	}
	if env.Header.EventType == "im.message.receive_v1" {
		if !d.markEventSeen(env.Header.EventID) {
			return nil, nil
		}
		d.dispatchMessageEvent(env.Event)
	}
	return nil, nil
}

// handleWebhookHTTP handles optional Feishu HTTP webhook callbacks (URL challenge + events + card actions),
// verifying X-Lark-Signature, decrypting AES-256-CBC EncryptKey payloads, and checking VerifyToken.
func (d *Driver) handleWebhookHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	payload := rawBody
	encKey := strings.TrimSpace(d.cfg.EncryptKey)
	hasSig := false
	if encKey != "" {
		sig := strings.TrimSpace(r.Header.Get("X-Lark-Signature"))
		if sig != "" {
			ts := r.Header.Get("X-Lark-Request-Timestamp")
			nonce := r.Header.Get("X-Lark-Request-Nonce")
			if !verifyFeishuSignature(ts, nonce, encKey, rawBody, sig) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			hasSig = true
		}

		var encWrap struct {
			Encrypt string `json:"encrypt"`
		}
		if json.Unmarshal(rawBody, &encWrap) != nil || encWrap.Encrypt == "" {
			// Do not permit plaintext downgrade when EncryptKey is configured.
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		plain, derr := decryptFeishuPayload(encWrap.Encrypt, encKey)
		if derr != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		payload = plain
	}

	var meta struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Token     string `json:"token"`
		Header    struct {
			Token string `json:"token"`
		} `json:"header"`
	}
	if err := json.Unmarshal(payload, &meta); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Feishu omits X-Lark-Signature on initial url_verification requests, but requires
	// signature verification on all subsequent event/card callbacks when EncryptKey is set.
	isChallenge := meta.Type == "url_verification" && meta.Challenge != ""
	if encKey != "" && !hasSig && !isChallenge {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	if token := strings.TrimSpace(d.cfg.VerifyToken); token != "" {
		got := meta.Token
		if got == "" {
			got = meta.Header.Token
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	if meta.Challenge != "" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"challenge": meta.Challenge})
		return
	}

	respData, herr := d.handleWSData(r.Context(), "", payload)
	if herr != nil {
		d.log("[channel:%s] webhook handler error: %v", d.cfg.Name, herr)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if len(respData) > 0 {
		_, _ = w.Write(respData)
		return
	}
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// verifyFeishuSignature checks X-Lark-Signature = hex(SHA256(timestamp + nonce + encryptKey + rawBody)).
func verifyFeishuSignature(timestamp, nonce, encryptKey string, rawBody []byte, gotSig string) bool {
	if timestamp == "" || nonce == "" || encryptKey == "" || gotSig == "" {
		return false
	}
	h := sha256.New()
	_, _ = h.Write([]byte(timestamp))
	_, _ = h.Write([]byte(nonce))
	_, _ = h.Write([]byte(encryptKey))
	_, _ = h.Write(rawBody)
	wantHex := hex.EncodeToString(h.Sum(nil))
	gotLower := strings.ToLower(strings.TrimSpace(gotSig))
	return subtle.ConstantTimeCompare([]byte(wantHex), []byte(gotLower)) == 1
}

// decryptFeishuPayload decrypts a Feishu webhook {"encrypt":"..."} value using AES-256-CBC
// with key = SHA256(encryptKey), 16-byte IV prefix, and constant-time PKCS#7 unpadding.
func decryptFeishuPayload(encB64, encryptKey string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encB64))
	if err != nil {
		return nil, errors.New("invalid base64 payload")
	}
	if len(raw) < aes.BlockSize*2 || (len(raw)-aes.BlockSize)%aes.BlockSize != 0 {
		return nil, errors.New("invalid ciphertext length")
	}
	key := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	iv := raw[:aes.BlockSize]
	ciphertext := raw[aes.BlockSize:]
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)
	return pkcs7Unpad(plain, aes.BlockSize)
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid ciphertext padding")
	}
	padByte := data[len(data)-1]
	pad := int(padByte)
	valid := subtle.ConstantTimeLessOrEq(1, pad) & subtle.ConstantTimeLessOrEq(pad, blockSize)
	start := len(data) - blockSize
	for i := 0; i < blockSize; i++ {
		inPad := subtle.ConstantTimeLessOrEq(blockSize-i, pad)
		eq := subtle.ConstantTimeByteEq(data[start+i], padByte)
		valid &= (1 - inPad) | eq
	}
	if valid != 1 {
		return nil, errors.New("invalid ciphertext padding")
	}
	return data[:len(data)-pad], nil
}

type feishuMention struct {
	Key string `json:"key"`
	ID  struct {
		OpenID string `json:"open_id"`
	} `json:"id"`
	Name string `json:"name"`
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
		MessageID   string          `json:"message_id"`
		RootID      string          `json:"root_id"`
		ParentID    string          `json:"parent_id"`
		ThreadID    string          `json:"thread_id"`
		ChatID      string          `json:"chat_id"`
		ChatType    string          `json:"chat_type"` // "p2p" | "group"
		MessageType string          `json:"message_type"`
		Content     string          `json:"content"`
		Mentions    []feishuMention `json:"mentions"`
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

	var botOpenID string
	var mentionedBot bool
	if !isGroup {
		mentionedBot = true
	} else {
		botOpenID = d.getBotOpenID(ctx)
		if botOpenID != "" {
			for _, m := range msg.Mentions {
				if m.ID.OpenID == botOpenID {
					mentionedBot = true
					break
				}
			}
			if !mentionedBot && msg.MessageType == "post" {
				mentionedBot = postMentionsUserID(msg.Content, botOpenID)
			}
		} else {
			// Fallback when bot/v3/info is unavailable: require at least one specific (non-@all) mention.
			for _, m := range msg.Mentions {
				if m.Key != "@_all" {
					mentionedBot = true
					break
				}
			}
		}
	}

	// Skip heavy media/quote downloads when the message will be ignored by group policy or ACL.
	senderID := ev.Sender.SenderID.OpenID
	if senderID == "" {
		senderID = ev.Sender.SenderID.UserID
	}
	if !d.cfg.AllowsUser(senderID) {
		return
	}
	if isGroup {
		if !d.cfg.AllowsChat(msg.ChatID) {
			return
		}
		switch d.cfg.EffectiveGroupPolicy() {
		case config.GroupPolicyDisabled:
			return
		case config.GroupPolicyMention:
			if !mentionedBot {
				return
			}
		}
	}

	text := extractFeishuMessageTextForBot(msg.MessageType, msg.Content, botOpenID)
	text = cleanFeishuMentions(text, msg.Mentions, botOpenID)

	var (
		attachments []channel.InboundAttachment
		mediaNotes  []string
		totalBytes  int
	)
	addAttachment := func(kind, rawName, fallbackExt, resType, key string) {
		data, ct, err := d.api.DownloadResource(ctx, msg.MessageID, key, resType)
		if err != nil {
			d.log("[channel:%s] download %s %q failed: %v", d.cfg.Name, kind, key, err)
			label := rawName
			if label == "" {
				label = key
			}
			mediaNotes = append(mediaNotes, fmt.Sprintf("[附件下载失败: %s (%v)]", label, err))
			return
		}
		if len(data) == 0 {
			return
		}
		if totalBytes+len(data) > maxInboundTotalBytes {
			mediaNotes = append(mediaNotes, fmt.Sprintf("[附件已跳过: 超出单条消息总大小限制 (%d MiB)]", maxInboundTotalBytes>>20))
			return
		}
		totalBytes += len(data)
		ext := fallbackExt
		if kind == "image" {
			ext = extFromContentType(ct)
		}
		fallbackName := sanitizeAttachmentFilename(key, "attachment") + ext
		fname := sanitizeAttachmentFilename(rawName, fallbackName)
		attachments = append(attachments, channel.InboundAttachment{
			Kind:     kind,
			Filename: fname,
			MIMEType: ct,
			Data:     data,
		})
	}

	switch msg.MessageType {
	case "image":
		var ic struct {
			ImageKey string `json:"image_key"`
		}
		if json.Unmarshal([]byte(msg.Content), &ic) == nil && ic.ImageKey != "" {
			addAttachment("image", "", ".png", "image", ic.ImageKey)
		}
	case "file":
		var fc struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(msg.Content), &fc) == nil && fc.FileKey != "" {
			addAttachment("file", fc.FileName, ".bin", "file", fc.FileKey)
		}
	case "audio":
		var ac struct {
			FileKey string `json:"file_key"`
		}
		if json.Unmarshal([]byte(msg.Content), &ac) == nil && ac.FileKey != "" {
			addAttachment("file", ac.FileKey+".opus", ".opus", "file", ac.FileKey)
		}
	case "media":
		var mc struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(msg.Content), &mc) == nil && mc.FileKey != "" {
			addAttachment("file", mc.FileName, ".mp4", "file", mc.FileKey)
		}
	case "post":
		imgKeys := extractPostImageKeys(msg.Content)
		if len(imgKeys) > maxPostImages {
			mediaNotes = append(mediaNotes, fmt.Sprintf("[富文本包含 %d 张图片，仅下载前 %d 张]", len(imgKeys), maxPostImages))
			imgKeys = imgKeys[:maxPostImages]
		}
		for _, imgKey := range imgKeys {
			addAttachment("image", "", ".png", "image", imgKey)
		}
	}

	if len(mediaNotes) > 0 {
		notice := strings.Join(mediaNotes, "\n")
		if text == "" {
			text = notice
		} else {
			text = text + "\n\n" + notice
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
		if msg.ThreadID != "" {
			threadKey = msg.ChatID + ":" + msg.ThreadID
		} else if msg.RootID != "" {
			threadKey = msg.ChatID + ":" + msg.RootID
		} else {
			threadKey = msg.ChatID + ":" + msg.MessageID
		}
	}

	d.mu.Lock()
	cb := d.onMsg
	d.mu.Unlock()
	if cb == nil {
		return
	}

	var drvCtx any
	if msg.ThreadID != "" {
		drvCtx = feishuThreadMeta{threadID: msg.ThreadID}
	}

	cb(ctx, channel.InboundMessage{
		ChannelName:   d.cfg.Name,
		ChannelType:   config.ChannelTypeFeishu,
		MessageID:     msg.MessageID,
		ChatID:        msg.ChatID,
		ThreadKey:     threadKey,
		IsGroup:       isGroup,
		MentionedBot:  mentionedBot,
		SenderID:      senderID,
		Text:          text,
		QuotedText:    quotedText,
		Attachments:   attachments,
		ReceivedAt:    time.Now().UTC(),
		DriverContext: drvCtx,
	})
}

func cleanFeishuMentions(text string, mentions []feishuMention, botOpenID string) string {
	if text == "" {
		return ""
	}
	if botOpenID != "" {
		type replPair struct {
			old string
			new string
		}
		pairs := make([]replPair, 0, len(mentions)*2)
		for _, m := range mentions {
			if m.Key == "" {
				continue
			}
			if m.ID.OpenID == botOpenID {
				pairs = append(pairs,
					replPair{old: m.Key + " ", new: ""},
					replPair{old: m.Key, new: ""},
				)
				if m.Name != "" {
					// Also strip @BotName emitted by "post" `at` elements.
					pairs = append(pairs,
						replPair{old: "@" + m.Name + " ", new: ""},
						replPair{old: "@" + m.Name, new: ""},
					)
				}
			} else if m.Name != "" {
				pairs = append(pairs, replPair{old: m.Key, new: "@" + m.Name})
			}
		}
		if len(pairs) > 0 {
			// Sort longest-key-first so @_user_10 matches before @_user_1, and apply in a
			// single pass so replacement names cannot be re-matched by later keys.
			slices.SortFunc(pairs, func(a, b replPair) int {
				if len(a.old) != len(b.old) {
					return len(b.old) - len(a.old)
				}
				return strings.Compare(a.old, b.old)
			})
			args := make([]string, 0, len(pairs)*2)
			for _, p := range pairs {
				args = append(args, p.old, p.new)
			}
			text = strings.NewReplacer(args...).Replace(text)
		}
		return strings.TrimSpace(text)
	}
	// Fallback when bot open_id is unknown: strip placeholder tokens cleanly.
	return strings.TrimSpace(mentionPlaceholderRe.ReplaceAllString(text, ""))
}

// handleCardAction handles Feishu card.action.trigger button clicks synchronously (<3s)
// to resolve pending tool approvals and return immediate Toast + updated Card JSON 2.0.
func (d *Driver) handleCardAction(eventID string, payload []byte) ([]byte, error) {
	if cached, ok := d.getCachedCardEvent(eventID); ok {
		return cached, nil
	}

	var ev struct {
		Header struct {
			EventID string `json:"event_id"`
		} `json:"header"`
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
	if eventID == "" {
		eventID = ev.Header.EventID
		if cached, ok := d.getCachedCardEvent(eventID); ok {
			return cached, nil
		}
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
		return marshalCardToast("error", "无效的审批操作"), nil
	}
	pending, err := d.broker.Resolve(aprID, dec, operator, d.cfg, true)
	if err != nil && errors.Is(err, channel.ErrUnauthorizedApprover) &&
		ev.Event.Operator.UserID != "" && ev.Event.Operator.UserID != operator {
		if altPending, altErr := d.broker.Resolve(aprID, dec, ev.Event.Operator.UserID, d.cfg, true); altErr == nil {
			pending = altPending
			err = nil
			operator = ev.Event.Operator.UserID
		}
	}
	if err != nil {
		if errors.Is(err, channel.ErrUnauthorizedApprover) {
			return marshalCardToast("warning", "无权执行此审批操作"), nil
		}
		if errors.Is(err, channel.ErrApprovalNotFound) {
			if cached, ok := d.getCachedApprovalOutcome(aprID); ok {
				return cached, nil
			}
			return marshalCardToast("info", "该审批已处理或已过期"), nil
		}
		return marshalCardToast("warning", channel.FormatUserError(err)), nil
	}

	templateColor := "green"
	if dec == channel.DecisionDeny {
		templateColor = "red"
	}

	var (
		label       string
		updatedCard map[string]any
	)
	if pending.Kind == channel.ApprovalKindAgent {
		label = dec.UserApprovalLabel()
		updatedCard = buildUserApprovalResultCard(label, templateColor, pending, operator)
		cardJSON, _ := json.Marshal(updatedCard)
		d.mu.Lock()
		if st, ok := d.userApprovals[aprID]; ok {
			st.resolvedCard = string(cardJSON)
			st.resolvedBy = operator
		}
		d.mu.Unlock()
	} else {
		label = dec.Label()
		updatedCard = buildStaticCard2(
			"工具执行审批 — "+label,
			templateColor,
			fmt.Sprintf("**工具**: `%s`\n**操作**: %s\n**审批人**: `%s`", pending.Request.ToolName, pending.Request.Summary, operator),
		)
	}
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
	d.putCachedCardEvent(eventID, b)
	d.putCachedApprovalOutcome(aprID, b)
	return b, nil
}

func marshalCardToast(kind, msg string) []byte {
	b, _ := json.Marshal(map[string]any{
		"toast": map[string]any{
			"type":    kind,
			"content": msg,
		},
	})
	return b
}

func (d *Driver) sendOrReply(ctx context.Context, inbound channel.InboundMessage, msgType, contentJSON string) (string, error) {
	if inbound.MessageID != "" {
		inThread := inbound.IsGroup && d.cfg.EffectiveSessionScope() == config.ChannelSessionScopeThread
		msgID, err := d.api.ReplyMessage(ctx, inbound.MessageID, msgType, contentJSON, inThread)
		if err == nil {
			return msgID, nil
		}
		if isNotFoundOrRecalled(err) && inbound.ChatID != "" {
			d.log("[channel:%s] reply target %s unavailable (%v); falling back to chat send", d.cfg.Name, inbound.MessageID, err)
			return d.api.SendMessage(ctx, inbound.ChatID, msgType, contentJSON)
		}
		return "", err
	}
	return d.api.SendMessage(ctx, inbound.ChatID, msgType, contentJSON)
}

func (d *Driver) sendToolMessage(ctx context.Context, inbound channel.InboundMessage, msgType, contentJSON string) (string, error) {
	inThread := inbound.IsGroup && d.cfg.EffectiveSessionScope() == config.ChannelSessionScopeThread
	if inThread && inbound.MessageID != "" {
		return d.sendOrReply(ctx, inbound, msgType, contentJSON)
	}
	return d.api.SendMessage(ctx, inbound.ChatID, msgType, contentJSON)
}

// feishuResponder renders streaming CardKit v1 cards (with automatic classic card fallback),
// live tool status indicators, 👀/✅ reactions, 30 KB multi-card splitting, and Card 2.0 approvals.
type feishuResponder struct {
	driver  *Driver
	inbound channel.InboundMessage
	turnCtx context.Context
	stream  *channel.StreamBuffer

	// apiMu serializes all card creation, streaming updates, and Finish calls so CardKit
	// sequence numbers are strictly ordered and classic PATCH updates never overwrite Finish.
	apiMu       sync.Mutex
	started     bool
	eyesReactID string
	cardID      string // CardKit v1 card entity ID (non-empty when streaming via CardKit)
	replyMsgID  string // Message ID of the bot's reply card (for PATCH fallback)
	useFallback bool
	seq         int

	aprMu        sync.Mutex
	approvalMsgs map[string]string // approval_id -> Feishu message_id
}

// OnRunStart implements channel.SessionAwareResponder. Called by Runtime only for real LLM turns
// (never for slash commands or pre-flight failures), triggering eager 👀 + streaming card creation.
func (r *feishuResponder) OnRunStart(_, _, _, _, _ string) {
	r.ensureStarted()
}

func (r *feishuResponder) ensureStarted() {
	r.apiMu.Lock()
	defer r.apiMu.Unlock()
	if r.started || r.stream.IsFinished() {
		return
	}
	r.started = true

	startCtx, cancel := context.WithTimeout(r.turnCtx, 10*time.Second)
	defer cancel()

	// Best-effort 👀 reaction to acknowledge receipt immediately on real LLM turns.
	if r.inbound.MessageID != "" {
		if rid, err := r.driver.api.AddReaction(startCtx, r.inbound.MessageID, "EYES"); err == nil {
			r.eyesReactID = rid
		}
	}
	if !r.driver.cfg.Streaming {
		return
	}

	// Attempt CardKit v1 streaming card first; gracefully degrade if app lacks cardkit:card:write.
	initialCard := buildStreamingCard2("思考中…")
	cardID, err := r.driver.api.CreateCardKitEntity(startCtx, initialCard)
	if err == nil && cardID != "" {
		contentBytes, _ := json.Marshal(map[string]any{
			"type": "card",
			"data": map[string]string{"card_id": cardID},
		})
		msgID, serr := r.driver.sendOrReply(startCtx, r.inbound, "interactive", string(contentBytes))
		if serr == nil {
			r.cardID = cardID
			r.replyMsgID = msgID
			r.seq = 1
			return
		}
		r.driver.log("[channel:%s] send CardKit entity failed (%v); falling back to static card PATCH", r.driver.cfg.Name, serr)
	} else if err != nil {
		r.driver.log("[channel:%s] create CardKit entity failed (%v); falling back to static card PATCH", r.driver.cfg.Name, err)
	}

	// Fallback: send classic interactive card and PATCH-update throttled.
	classic := buildStaticCard2JSON("", "blue", "思考中…")
	if msgID, serr := r.driver.sendOrReply(startCtx, r.inbound, "interactive", classic); serr == nil {
		r.replyMsgID = msgID
		r.useFallback = true
	}
}

func (r *feishuResponder) OnThinkingDelta(text string) {
	if text == "" {
		return
	}
	r.ensureStarted()
	r.apiMu.Lock()
	minGap := 500 * time.Millisecond
	if r.useFallback {
		minGap = 700 * time.Millisecond
	}
	r.apiMu.Unlock()
	if r.stream.OnThinkingDelta(text, minGap) {
		r.flushStream(false)
	}
}

func (r *feishuResponder) OnTextDelta(text string) {
	if text == "" {
		return
	}
	r.ensureStarted()
	r.apiMu.Lock()
	minGap := 150 * time.Millisecond
	if r.useFallback {
		minGap = 700 * time.Millisecond
	}
	r.apiMu.Unlock()
	if r.stream.OnTextDelta(text, minGap) {
		r.flushStream(false)
	}
}

func (r *feishuResponder) OnToolCallStart(_, _, summary string) {
	r.ensureStarted()
	r.stream.OnToolCallStart(summary)
	r.flushStream(true)
}

func (r *feishuResponder) OnToolCallResult(_, _ string, _ tools.Result) {
	r.stream.OnToolCallResult()
}

func (r *feishuResponder) OnSubagentStart(targetAgent, _ string, _ int) {
	r.ensureStarted()
	r.stream.OnSubagentStart(targetAgent)
	r.flushStream(true)
}

func (r *feishuResponder) OnSubagentEnd(string, error) {
	r.stream.OnSubagentEnd()
}

func (r *feishuResponder) OnUsage(llm.Usage) {}
func (r *feishuResponder) OnTurnEnd(string)  {}

func (r *feishuResponder) flushStream(force bool) {
	r.apiMu.Lock()
	defer r.apiMu.Unlock()

	if r.cardID == "" && !r.useFallback {
		return
	}
	minGap := 120 * time.Millisecond
	if r.useFallback {
		minGap = 700 * time.Millisecond
	}
	content, ok := r.stream.BeginFlush(force, minGap)
	if !ok {
		return
	}
	content = truncateStreamingMarkdown(content, feishuMaxCardBodyBytes)

	fCtx, cancel := context.WithTimeout(r.turnCtx, 5*time.Second)
	defer cancel()

	if r.cardID != "" {
		r.seq++
		if err := r.driver.api.StreamCardElement(fCtx, r.cardID, feishuStreamElemID, content, r.seq); err != nil && fCtx.Err() == nil {
			r.driver.log("[channel:%s] CardKit stream update error: %v", r.driver.cfg.Name, err)
		}
	} else if r.useFallback && r.replyMsgID != "" {
		if err := r.driver.api.PatchMessage(fCtx, r.replyMsgID, buildStaticCard2JSON("", "blue", content)); err != nil && fCtx.Err() == nil {
			r.driver.log("[channel:%s] card PATCH stream update error: %v", r.driver.cfg.Name, err)
		}
	}
}

func (r *feishuResponder) Finish(ctx context.Context, finalText string, turnErr error) error {
	finalText = r.stream.MarkFinished(finalText)

	r.apiMu.Lock()
	defer r.apiMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()

	rendered := channel.FormatFinalText(finalText, turnErr)
	chunks := channel.SplitUTF8Chunks(rendered, feishuMaxCardBodyBytes)
	color := "blue"
	if turnErr != nil {
		color = "orange"
	}

	var deliveryErr error
	switch {
	case r.cardID != "":
		r.seq++
		seq1 := r.seq
		streamErr := r.driver.api.StreamCardElement(cleanCtx, r.cardID, feishuStreamElemID, chunks[0], seq1)
		r.seq++
		seq2 := r.seq
		settingsErr := r.driver.api.UpdateCardSettings(cleanCtx, r.cardID, buildCardCloseSettingsJSON(rendered), seq2)
		if streamErr != nil || settingsErr != nil {
			r.driver.log("[channel:%s] CardKit finalize failed (stream=%v settings=%v); attempting UpdateCardFull fallback",
				r.driver.cfg.Name, streamErr, settingsErr)
			r.seq++
			seq3 := r.seq
			if fullErr := r.driver.api.UpdateCardFull(cleanCtx, r.cardID, buildStaticCard2JSON("", color, chunks[0]), seq3); fullErr != nil {
				r.driver.log("[channel:%s] CardKit UpdateCardFull failed (%v); sending new card", r.driver.cfg.Name, fullErr)
				if _, serr := r.driver.sendOrReply(cleanCtx, r.inbound, "interactive", buildStaticCard2JSON("", color, chunks[0])); serr != nil {
					deliveryErr = serr
				}
			}
		}
		if deliveryErr == nil && len(chunks) > 1 {
			deliveryErr = r.sendContinuationCards(cleanCtx, color, chunks[1:])
		}

	case r.useFallback && r.replyMsgID != "":
		if err := r.driver.api.PatchMessage(cleanCtx, r.replyMsgID, buildStaticCard2JSON("", color, chunks[0])); err != nil {
			r.driver.log("[channel:%s] card PATCH finalize failed (%v); sending new card", r.driver.cfg.Name, err)
			if _, serr := r.driver.sendOrReply(cleanCtx, r.inbound, "interactive", buildStaticCard2JSON("", color, chunks[0])); serr != nil {
				deliveryErr = serr
			}
		}
		if deliveryErr == nil && len(chunks) > 1 {
			deliveryErr = r.sendContinuationCards(cleanCtx, color, chunks[1:])
		}

	default:
		// Non-streaming path or instant slash commands (no streaming card created).
		for _, chunk := range chunks {
			if _, err := r.driver.sendOrReply(cleanCtx, r.inbound, "interactive", buildStaticCard2JSON("", color, chunk)); err != nil {
				deliveryErr = err
				break
			}
		}
	}

	// Swap 👀 reaction for ✅ AFTER delivering the final reply so user latency is minimized.
	if r.started && r.inbound.MessageID != "" {
		if r.eyesReactID != "" {
			_ = r.driver.api.DeleteReaction(cleanCtx, r.inbound.MessageID, r.eyesReactID)
		}
		if turnErr == nil && deliveryErr == nil {
			_, _ = r.driver.api.AddReaction(cleanCtx, r.inbound.MessageID, "DONE")
		}
	}
	return deliveryErr
}

func (r *feishuResponder) sendContinuationCards(ctx context.Context, color string, rest []string) error {
	for _, chunk := range rest {
		if _, err := r.driver.sendOrReply(ctx, r.inbound, "interactive", buildStaticCard2JSON("", color, chunk)); err != nil {
			return err
		}
	}
	return nil
}

func (r *feishuResponder) Approver(sessionKey, requesterID string, isGroup bool) tools.Approver {
	patchStaleCard := func(ctx context.Context, p *channel.PendingApproval, statusTitle, toastMsg string) {
		r.aprMu.Lock()
		msgID := r.approvalMsgs[p.ID]
		delete(r.approvalMsgs, p.ID)
		r.aprMu.Unlock()

		updatedCard := buildStaticCard2(
			"工具执行审批 — "+statusTitle,
			"grey",
			fmt.Sprintf("**工具**: `%s`\n**操作**: %s\n**状态**: %s", p.Request.ToolName, p.Request.Summary, statusTitle),
		)
		respBytes, _ := json.Marshal(map[string]any{
			"toast": map[string]any{
				"type":    "info",
				"content": toastMsg,
			},
			"card": map[string]any{
				"type": "raw",
				"data": updatedCard,
			},
		})
		r.driver.putCachedApprovalOutcome(p.ID, respBytes)

		if msgID != "" {
			cardJSON, _ := json.Marshal(updatedCard)
			if err := r.driver.api.PatchMessage(ctx, msgID, string(cardJSON)); err != nil {
				r.driver.log("[channel:%s] patch expired/canceled approval card %s failed: %v", r.driver.cfg.Name, msgID, err)
			}
		}
	}

	return &channel.BrokerApprover{
		Broker:      r.driver.broker,
		SessionKey:  sessionKey,
		RequesterID: requesterID,
		IsGroup:     isGroup,
		Timeout:     r.driver.cfg.EffectiveApprovalTimeout(),
		SendPrompt: func(ctx context.Context, p *channel.PendingApproval) error {
			card := buildApprovalCardJSON(p)
			msgID, err := r.driver.sendOrReply(ctx, r.inbound, "interactive", card)
			if err != nil {
				return err
			}
			if msgID != "" {
				r.aprMu.Lock()
				r.approvalMsgs[p.ID] = msgID
				r.aprMu.Unlock()
			}
			return nil
		},
		OnTimeout: func(ctx context.Context, p *channel.PendingApproval) {
			patchStaleCard(ctx, p, "⏱️ 已超时", "该审批已超时")
		},
		OnCancel: func(ctx context.Context, p *channel.PendingApproval) {
			patchStaleCard(ctx, p, "🚫 已取消", "该审批已取消")
		},
	}
}

// UserApprovalRequester implements channel.UserApprovalCapableResponder so agents with
// approval_users can dispatch separate interactive Card 2.0 DM cards directly to each approver.
func (r *feishuResponder) UserApprovalRequester(sessionKey, requesterID string, isGroup bool) tools.UserApprovalRequester {
	return &feishuUserApprovalRequester{
		driver:      r.driver,
		inbound:     r.inbound,
		sessionKey:  sessionKey,
		requesterID: requesterID,
		isGroup:     isGroup,
	}
}

type feishuUserApprovalRequester struct {
	driver      *Driver
	inbound     channel.InboundMessage
	sessionKey  string
	requesterID string
	isGroup     bool
}

func (u *feishuUserApprovalRequester) RequestUserApproval(ctx context.Context, req tools.UserApprovalRequest) (tools.UserApprovalResult, error) {
	d := u.driver
	p := d.broker.RegisterUserApproval("", u.sessionKey, u.requesterID, u.isGroup, req)
	if len(p.AllowedApprovers) == 0 {
		d.broker.Cancel(p.ID)
		return tools.UserApprovalResult{}, errors.New("no valid approval_users configured")
	}

	state := &feishuUserApprovalState{}
	d.mu.Lock()
	d.userApprovals[p.ID] = state
	d.mu.Unlock()

	cardJSON := buildUserApprovalCardJSON(p, d.cfg.Name, u.inbound)
	var (
		delivered int
		sendErrs  []string
	)
	for _, approverID := range p.AllowedApprovers {
		d.mu.Lock()
		alreadyResolved := state.resolvedCard != ""
		d.mu.Unlock()
		if alreadyResolved {
			break
		}
		idType := inferFeishuReceiveIDType(approverID)
		msgID, err := d.api.SendMessageTo(ctx, idType, approverID, "interactive", cardJSON)
		if err != nil {
			d.log("[channel:%s] send approval card to %s (%s) failed: %v", d.cfg.Name, approverID, idType, err)
			sendErrs = append(sendErrs, fmt.Sprintf("%s: %v", approverID, err))
			continue
		}
		delivered++
		if msgID == "" {
			continue
		}
		var latePatchCard string
		d.mu.Lock()
		if state.resolvedCard != "" {
			if state.resolvedBy != approverID {
				latePatchCard = state.resolvedCard
			}
		} else {
			state.cards = append(state.cards, sentApprovalCard{approverID: approverID, messageID: msgID})
		}
		d.mu.Unlock()
		if latePatchCard != "" {
			pCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if perr := d.api.PatchMessage(pCtx, msgID, latePatchCard); perr != nil {
				d.log("[channel:%s] patch late approval card %s failed: %v", d.cfg.Name, msgID, perr)
			}
			cancel()
		}
	}

	if delivered == 0 {
		d.broker.Cancel(p.ID)
		d.mu.Lock()
		delete(d.userApprovals, p.ID)
		d.mu.Unlock()
		return tools.UserApprovalResult{}, fmt.Errorf("failed to deliver approval card to any approval_users (%s)", strings.Join(sendErrs, "; "))
	}

	decision, operatorID, err := d.broker.Wait(ctx, p, d.cfg.EffectiveApprovalTimeout())
	if err != nil {
		statusTitle := "🚫 已取消"
		toastMsg := "该审批已取消"
		reason := "canceled"
		if errors.Is(err, channel.ErrApprovalTimeout) {
			statusTitle = "⏱️ 已超时"
			toastMsg = "该审批已超时"
			reason = "timed out"
		}
		staleCard := buildUserApprovalResultCard(statusTitle, "grey", p, "")
		staleJSON, _ := json.Marshal(staleCard)
		respBytes, _ := json.Marshal(map[string]any{
			"toast": map[string]any{"type": "info", "content": toastMsg},
			"card":  map[string]any{"type": "raw", "data": staleCard},
		})
		d.putCachedApprovalOutcome(p.ID, respBytes)

		d.mu.Lock()
		state.resolvedCard = string(staleJSON)
		cards := append([]sentApprovalCard(nil), state.cards...)
		delete(d.userApprovals, p.ID)
		d.mu.Unlock()

		pCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		for _, c := range cards {
			if perr := d.api.PatchMessage(pCtx, c.messageID, string(staleJSON)); perr != nil {
				d.log("[channel:%s] patch stale user approval card %s failed: %v", d.cfg.Name, c.messageID, perr)
			}
		}
		cancel()
		if errors.Is(err, channel.ErrApprovalTimeout) {
			return tools.UserApprovalResult{Approved: false, Reason: reason}, tools.ErrApprovalTimeout
		}
		return tools.UserApprovalResult{}, err
	}

	color := "green"
	if decision == channel.DecisionDeny {
		color = "red"
	}
	d.mu.Lock()
	resolvedJSON := state.resolvedCard
	cards := append([]sentApprovalCard(nil), state.cards...)
	delete(d.userApprovals, p.ID)
	d.mu.Unlock()
	if resolvedJSON == "" {
		b, _ := json.Marshal(buildUserApprovalResultCard(decision.UserApprovalLabel(), color, p, operatorID))
		resolvedJSON = string(b)
	}

	pCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	for _, c := range cards {
		if c.approverID == operatorID {
			continue
		}
		if perr := d.api.PatchMessage(pCtx, c.messageID, resolvedJSON); perr != nil {
			d.log("[channel:%s] patch sibling user approval card %s failed: %v", d.cfg.Name, c.messageID, perr)
		}
	}
	cancel()

	return tools.UserApprovalResult{
		Approved:   decision == channel.DecisionOnce || decision == channel.DecisionSession,
		ApproverID: operatorID,
	}, nil
}

func inferFeishuReceiveIDType(id string) string {
	switch {
	case strings.HasPrefix(id, "ou_"):
		return "open_id"
	case strings.HasPrefix(id, "on_"):
		return "union_id"
	case strings.HasPrefix(id, "oc_"):
		return "chat_id"
	default:
		return "user_id"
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
	if _, err := h.driver.sendToolMessage(ctx, h.inbound, "file", string(content)); err != nil {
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
	if _, err := h.driver.sendToolMessage(ctx, h.inbound, "image", string(content)); err != nil {
		return "", err
	}
	return fmt.Sprintf("Uploaded and sent image %s to Feishu chat (image_key=%s).", filename, imgKey), nil
}

func (h *feishuTurnHandles) ReadHistory(ctx context.Context, limit int) ([]channel.HistoryMessage, error) {
	if h.inbound.IsGroup && h.driver.cfg.EffectiveSessionScope() == config.ChannelSessionScopeThread {
		if meta, ok := h.inbound.DriverContext.(feishuThreadMeta); ok && meta.threadID != "" {
			return h.driver.api.ListHistory(ctx, "thread", meta.threadID, limit)
		}
	}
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
	color := normalizeCardColor(in.Color)
	chunks := channel.SplitUTF8Chunks(in.Markdown, feishuMaxCardBodyBytes)
	var lastMsgID string
	for i, chunk := range chunks {
		title := in.Title
		if len(chunks) > 1 {
			title = fmt.Sprintf("%s (%d/%d)", in.Title, i+1, len(chunks))
		}
		cardJSON := buildStaticCard2JSON(title, color, chunk)
		msgID, err := t.driver.sendToolMessage(ctx, t.inbound, "interactive", cardJSON)
		if err != nil {
			return tools.ErrorResult(fmt.Sprintf("send feishu card: %v", err)), nil
		}
		lastMsgID = msgID
	}
	if len(chunks) > 1 {
		return tools.TextResult(fmt.Sprintf("Sent Feishu card %q in %d parts (last message_id=%s).", in.Title, len(chunks), lastMsgID)), nil
	}
	return tools.TextResult(fmt.Sprintf("Sent Feishu card %q (message_id=%s).", in.Title, lastMsgID)), nil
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

func normalizeCardColor(raw string) string {
	c := strings.ToLower(strings.TrimSpace(raw))
	if c == "gray" {
		c = "grey"
	}
	if validCardColors[c] {
		return c
	}
	return "blue"
}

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

func buildCardCloseSettingsJSON(finalText string) string {
	summary := buildCardSummary(finalText)
	settings := map[string]any{
		"config": map[string]any{
			"streaming_mode": false,
			"summary": map[string]string{
				"content": summary,
			},
		},
	}
	b, _ := json.Marshal(settings)
	return string(b)
}

func buildCardSummary(md string) string {
	s := strings.ReplaceAll(md, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "回复已完成"
	}
	if len(s) > 120 {
		s = channel.TruncateUTF8Bytes(s, 117) + "…"
	}
	return s
}

func truncateStreamingMarkdown(md string, maxBytes int) string {
	if maxBytes <= 0 || len(md) <= maxBytes {
		return md
	}
	const suffix = "\n\n…（内容较长，完成后将自动分段发送）"
	headMax := maxBytes - len(suffix)
	if headMax < 64 {
		return channel.TruncateUTF8Bytes(md, maxBytes)
	}
	return channel.TruncateUTF8Bytes(md, headMax) + suffix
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
			"template": normalizeCardColor(templateColor),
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

// buildApprovalCardJSON builds a valid Feishu Card JSON 2.0 approval card using
// column_set + button elements with element_id and behaviors callback arrays
// (Card 1.0 "tag": "action" is deprecated/rejected in schema 2.0).
func buildApprovalCardJSON(p *channel.PendingApproval) string {
	var body strings.Builder
	fmt.Fprintf(&body, "**工具**: `%s`\n**操作**: %s", p.Request.ToolName, p.Request.Summary)
	if d := strings.TrimSpace(p.Request.Detail); d != "" {
		runes := []rune(d)
		if len(runes) > 600 {
			d = string(runes[:600]) + "…"
		}
		fmt.Fprintf(&body, "\n\n%s", fencedCodeBlock(d))
	}

	makeBtn := func(elemID, btnType, text string, dec channel.ApprovalDecision) map[string]any {
		return map[string]any{
			"tag":   "column",
			"width": "auto",
			"elements": []any{
				map[string]any{
					"tag":        "button",
					"element_id": elemID,
					"type":       btnType,
					"text":       map[string]string{"tag": "plain_text", "content": text},
					"behaviors": []any{
						map[string]any{
							"type": "callback",
							"value": map[string]string{
								"weft_approval_id": p.ID,
								"decision":         string(dec),
							},
						},
					},
				},
			},
		}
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
					"tag":                "column_set",
					"flex_mode":          "none",
					"horizontal_spacing": "small",
					"columns": []any{
						makeBtn("btn_approve_once", "primary", "同意一次", channel.DecisionOnce),
						makeBtn("btn_approve_session", "default", "本会话允许", channel.DecisionSession),
						makeBtn("btn_approve_deny", "danger", "拒绝", channel.DecisionDeny),
					},
				},
			},
		},
	}
	b, _ := json.Marshal(card)
	return string(b)
}

func buildUserApprovalCardJSON(p *channel.PendingApproval, channelName string, inbound channel.InboundMessage) string {
	var body strings.Builder
	fmt.Fprintf(&body, "**操作**: %s", clampFeishuRunes(singleLineFeishu(p.Title), 140))
	if req := strings.TrimSpace(p.RequesterID); req != "" {
		fmt.Fprintf(&body, "\n**发起人**: `%s`", req)
	}
	if ag := strings.TrimSpace(p.AgentName); ag != "" {
		fmt.Fprintf(&body, "\n**Agent**: `%s`", ag)
	}
	if channelName != "" {
		scope := "私聊"
		if inbound.IsGroup {
			scope = "群聊"
			if inbound.ChatID != "" {
				scope = fmt.Sprintf("群聊 `%s`", inbound.ChatID)
			}
		}
		fmt.Fprintf(&body, "\n**来源**: `%s` (%s)", channelName, scope)
	}
	if reason := strings.TrimSpace(p.Reason); reason != "" {
		fmt.Fprintf(&body, "\n**原因**: %s", clampFeishuRunes(reason, 1000))
	}
	if details := strings.TrimSpace(p.Details); details != "" {
		fmt.Fprintf(&body, "\n\n**详情**:\n%s", fencedCodeBlock(clampFeishuRunes(details, 1500)))
	}

	makeBtn := func(elemID, btnType, text string, dec channel.ApprovalDecision) map[string]any {
		return map[string]any{
			"tag":   "column",
			"width": "auto",
			"elements": []any{
				map[string]any{
					"tag":        "button",
					"element_id": elemID,
					"type":       btnType,
					"text":       map[string]string{"tag": "plain_text", "content": text},
					"behaviors": []any{
						map[string]any{
							"type": "callback",
							"value": map[string]string{
								"weft_approval_id": p.ID,
								"decision":         string(dec),
							},
						},
					},
				},
			},
		}
	}

	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"template": "orange",
			"title": map[string]string{
				"tag":     "plain_text",
				"content": "敏感操作审批请求",
			},
		},
		"body": map[string]any{
			"elements": []any{
				map[string]any{"tag": "markdown", "content": body.String()},
				map[string]any{
					"tag":                "column_set",
					"flex_mode":          "none",
					"horizontal_spacing": "small",
					"columns": []any{
						makeBtn("btn_user_approve", "primary", "批准", channel.DecisionOnce),
						makeBtn("btn_user_deny", "danger", "拒绝", channel.DecisionDeny),
					},
				},
			},
		},
	}
	b, _ := json.Marshal(card)
	return string(b)
}

func buildUserApprovalResultCard(statusLabel, templateColor string, p *channel.PendingApproval, operator string) map[string]any {
	var body strings.Builder
	fmt.Fprintf(&body, "**操作**: %s", clampFeishuRunes(singleLineFeishu(p.Title), 140))
	if req := strings.TrimSpace(p.RequesterID); req != "" {
		fmt.Fprintf(&body, "\n**发起人**: `%s`", req)
	}
	if ag := strings.TrimSpace(p.AgentName); ag != "" {
		fmt.Fprintf(&body, "\n**Agent**: `%s`", ag)
	}
	if reason := strings.TrimSpace(p.Reason); reason != "" {
		fmt.Fprintf(&body, "\n**原因**: %s", clampFeishuRunes(reason, 600))
	}
	if op := strings.TrimSpace(operator); op != "" {
		fmt.Fprintf(&body, "\n**审批人**: `%s`", op)
	}
	fmt.Fprintf(&body, "\n**状态**: %s", statusLabel)
	return buildStaticCard2("敏感操作审批 — "+statusLabel, templateColor, body.String())
}

func singleLineFeishu(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func clampFeishuRunes(s string, maxRunes int) string {
	runes := []rune(strings.TrimSpace(s))
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return string(runes)
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func fencedCodeBlock(s string) string {
	maxRun, cur := 0, 0
	for _, r := range s {
		if r == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	fenceLen := 3
	if maxRun >= 3 {
		fenceLen = maxRun + 1
	}
	fence := strings.Repeat("`", fenceLen)
	return fence + "\n" + s + "\n" + fence
}

func unwrapPostContent(contentJSON string) map[string]any {
	var post map[string]any
	if json.Unmarshal([]byte(contentJSON), &post) != nil || post == nil {
		return nil
	}
	if _, hasContent := post["content"]; hasContent {
		return post
	}
	// Deterministic locale preference before falling back to lexicographically sorted keys.
	for _, loc := range []string{"zh_cn", "en_us", "ja_jp"} {
		if sub, ok := post[loc].(map[string]any); ok {
			if _, ok2 := sub["content"]; ok2 {
				return sub
			}
		}
	}
	keys := make([]string, 0, len(post))
	for k := range post {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if sub, ok := post[k].(map[string]any); ok {
			if _, ok2 := sub["content"]; ok2 {
				return sub
			}
		}
	}
	return nil
}

func extractFeishuMessageText(msgType, contentJSON string) string {
	return extractFeishuMessageTextForBot(msgType, contentJSON, "")
}

func extractFeishuMessageTextForBot(msgType, contentJSON, botOpenID string) string {
	switch msgType {
	case "text":
		var tc struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(contentJSON), &tc) == nil {
			return strings.TrimSpace(tc.Text)
		}
	case "post":
		post := unwrapPostContent(contentJSON)
		if post == nil {
			return ""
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
					case "text":
						if s, _ := m["text"].(string); s != "" {
							line.WriteString(s)
						}
					case "a":
						txt, _ := m["text"].(string)
						href, _ := m["href"].(string)
						txt = strings.TrimSpace(txt)
						href = strings.TrimSpace(href)
						switch {
						case txt != "" && href != "" && txt != href:
							fmt.Fprintf(&line, "[%s](%s)", txt, href)
						case txt != "":
							line.WriteString(txt)
						case href != "":
							line.WriteString(href)
						}
					case "at":
						if botOpenID != "" {
							if uid, _ := m["user_id"].(string); uid == botOpenID {
								continue
							}
						}
						if s, _ := m["user_name"].(string); s != "" {
							line.WriteString("@" + s)
						}
					case "md":
						if s, _ := m["text"].(string); s != "" {
							line.WriteString(s)
						}
					case "code_block":
						code, _ := m["text"].(string)
						lang, _ := m["language"].(string)
						if strings.TrimSpace(code) != "" {
							if line.Len() > 0 {
								line.WriteByte('\n')
							}
							if lang != "" {
								fmt.Fprintf(&line, "```%s\n%s\n```", strings.TrimSpace(lang), code)
							} else {
								line.WriteString(fencedCodeBlock(code))
							}
						}
					}
				}
				if s := strings.TrimSpace(line.String()); s != "" {
					lines = append(lines, s)
				}
			}
		}
		return strings.Join(lines, "\n")
	case "interactive":
		return extractInteractiveCardText(contentJSON)
	case "merge_forward":
		return "[合并转发消息]"
	case "share_chat":
		var sc struct {
			ChatID string `json:"chat_id"`
		}
		if json.Unmarshal([]byte(contentJSON), &sc) == nil && sc.ChatID != "" {
			return "[分享群聊: " + sc.ChatID + "]"
		}
		return "[分享群聊]"
	case "share_user":
		var su struct {
			UserID string `json:"user_id"`
		}
		if json.Unmarshal([]byte(contentJSON), &su) == nil && su.UserID != "" {
			return "[分享名片: " + su.UserID + "]"
		}
		return "[分享名片]"
	}
	return ""
}

// extractFeishuMessageSummary extracts human-readable text for quoted messages and history,
// including concise labels for pure media/file messages.
func extractFeishuMessageSummary(msgType, contentJSON string) string {
	if txt := extractFeishuMessageText(msgType, contentJSON); txt != "" {
		return txt
	}
	switch msgType {
	case "file":
		var fc struct {
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(contentJSON), &fc) == nil && strings.TrimSpace(fc.FileName) != "" {
			return "[文件: " + strings.TrimSpace(fc.FileName) + "]"
		}
		return "[文件]"
	case "image":
		return "[图片]"
	case "audio":
		return "[语音消息]"
	case "media":
		var mc struct {
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(contentJSON), &mc) == nil && strings.TrimSpace(mc.FileName) != "" {
			return "[视频: " + strings.TrimSpace(mc.FileName) + "]"
		}
		return "[视频]"
	}
	return ""
}

func extractInteractiveCardText(contentJSON string) string {
	var card map[string]any
	if json.Unmarshal([]byte(contentJSON), &card) != nil || card == nil {
		return ""
	}
	var parts []string
	if title, ok := card["title"].(string); ok && strings.TrimSpace(title) != "" {
		parts = append(parts, strings.TrimSpace(title))
	}
	if hdr, ok := card["header"].(map[string]any); ok {
		if tObj, ok := hdr["title"].(map[string]any); ok {
			if c, _ := tObj["content"].(string); strings.TrimSpace(c) != "" {
				parts = append(parts, strings.TrimSpace(c))
			}
		}
	}
	if body, ok := card["body"].(map[string]any); ok {
		collectCardElementsText(body["elements"], &parts)
	}
	collectCardElementsText(card["elements"], &parts)
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func collectCardElementsText(node any, parts *[]string) {
	switch v := node.(type) {
	case []any:
		for _, item := range v {
			collectCardElementsText(item, parts)
		}
	case map[string]any:
		tag, _ := v["tag"].(string)
		switch tag {
		case "markdown", "lark_md", "plain_text", "text":
			if c, _ := v["content"].(string); strings.TrimSpace(c) != "" {
				*parts = append(*parts, strings.TrimSpace(c))
			} else if t, _ := v["text"].(string); strings.TrimSpace(t) != "" {
				*parts = append(*parts, strings.TrimSpace(t))
			}
		case "div":
			if textObj, ok := v["text"].(map[string]any); ok {
				if c, _ := textObj["content"].(string); strings.TrimSpace(c) != "" {
					*parts = append(*parts, strings.TrimSpace(c))
				}
			}
			if fields, ok := v["fields"].([]any); ok {
				for _, f := range fields {
					if fm, ok := f.(map[string]any); ok {
						if to, ok := fm["text"].(map[string]any); ok {
							if c, _ := to["content"].(string); strings.TrimSpace(c) != "" {
								*parts = append(*parts, strings.TrimSpace(c))
							}
						}
					}
				}
			}
		case "column_set":
			collectCardElementsText(v["columns"], parts)
		case "column", "collapsible_panel", "form":
			collectCardElementsText(v["elements"], parts)
		case "note":
			collectCardElementsText(v["elements"], parts)
		default:
			if elems, ok := v["elements"]; ok {
				collectCardElementsText(elems, parts)
			}
		}
	}
}

func extractPostImageKeys(contentJSON string) []string {
	post := unwrapPostContent(contentJSON)
	if post == nil {
		return nil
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

func postMentionsUserID(contentJSON, openID string) bool {
	if openID == "" {
		return false
	}
	post := unwrapPostContent(contentJSON)
	if post == nil {
		return false
	}
	rows, ok := post["content"].([]any)
	if !ok {
		return false
	}
	for _, row := range rows {
		items, ok := row.([]any)
		if !ok {
			continue
		}
		for _, it := range items {
			m, ok := it.(map[string]any)
			if !ok || m["tag"] != "at" {
				continue
			}
			if uid, _ := m["user_id"].(string); uid == openID {
				return true
			}
		}
	}
	return false
}

func extFromContentType(ct string) string {
	mt := strings.ToLower(strings.TrimSpace(ct))
	if parsed, _, err := mime.ParseMediaType(mt); err == nil {
		mt = parsed
	}
	switch mt {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/bmp":
		return ".bmp"
	case "image/png":
		return ".png"
	default:
		return ".png"
	}
}

func sanitizeAttachmentFilename(raw, fallback string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	s = path.Base(s)
	if s == "" || s == "." || s == ".." || s == "/" {
		return fallback
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == 0 {
			sb.WriteByte('_')
			continue
		}
		sb.WriteRune(r)
	}
	out := strings.TrimLeft(strings.TrimSpace(sb.String()), ".")
	if out == "" {
		return fallback
	}
	return out
}
