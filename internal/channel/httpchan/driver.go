package httpchan

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

const (
	defaultHTTPUser = "http_user"

	// Base64 expands binary payloads by 4/3, so allow ~28.7 MiB JSON for a 20 MiB image plus text/metadata.
	maxTurnJSONBytes    = (session.MaxAssetBytes*4)/3 + 2*1024*1024
	maxSmallJSONBytes   = 16 * 1024
	maxUploadBodyBytes  = session.MaxAssetBytes + 1024*1024
	maxMultipartMem     = 4 * 1024 * 1024
	maxImagesPerTurn    = 10
	defaultSSEKeepalive = 15 * time.Second
)

// Driver implements the generic HTTP + SSE channel (`type: http`).
// It exposes a channel-agnostic REST/SSE API for web UIs, custom gateways, and automation.
type Driver struct {
	cfg          *config.ChannelConfig
	broker       *channel.ApprovalBroker
	sseKeepalive time.Duration

	mu      sync.Mutex
	runtime *channel.Runtime
	logf    func(format string, args ...any)
}

// New creates a new generic HTTP/SSE channel Driver.
// AttachRuntime must be called before serving HTTP requests (handled automatically by serve setup).
func New(cfg *config.ChannelConfig) *Driver {
	return &Driver{
		cfg:          cfg,
		broker:       channel.NewApprovalBroker(),
		sseKeepalive: defaultSSEKeepalive,
	}
}

// AttachRuntime connects the driver to the active Runtime for synchronous SSE streaming,
// cancellation, and sandboxed file upload/download endpoints.
func (d *Driver) AttachRuntime(rt *channel.Runtime) {
	d.mu.Lock()
	d.runtime = rt
	d.mu.Unlock()
}

// SetLogger implements channel.LoggerAware.
func (d *Driver) SetLogger(logf func(format string, args ...any)) {
	d.mu.Lock()
	d.logf = logf
	d.mu.Unlock()
}

func (d *Driver) log(format string, args ...any) {
	d.mu.Lock()
	fn := d.logf
	d.mu.Unlock()
	if fn != nil {
		fn(format, args...)
	}
}

func (d *Driver) Name() string                  { return d.cfg.Name }
func (d *Driver) Config() *config.ChannelConfig { return d.cfg }
func (d *Driver) Close() error                  { return nil }

func (d *Driver) Capabilities() channel.Capabilities {
	return channel.Capabilities{
		Streaming:       d.cfg.Streaming,
		FileUpload:      true,
		ImageUpload:     true,
		GroupChats:      true,
		InteractiveCard: true,
		MarkdownDialect: "Standard GitHub-Flavored Markdown",
	}
}

func (d *Driver) Start(ctx context.Context, _ func(context.Context, channel.InboundMessage)) error {
	tok := strings.TrimSpace(d.cfg.AuthToken)
	rawTok := strings.TrimSpace(d.cfg.RawAuthToken)
	if tok == "" && rawTok != "" {
		d.log("[channel:%s] ERROR: auth_token %q resolved to empty; failing closed with HTTP 503 until configured", d.cfg.Name, rawTok)
	} else if tok == "" {
		d.log("[channel:%s] WARNING: HTTP channel has no auth_token configured; endpoints are accessible without authentication", d.cfg.Name)
	}
	<-ctx.Done()
	return nil
}

func (d *Driver) NewResponder(_ context.Context, _ channel.InboundMessage) (channel.TurnResponder, error) {
	return newBufferedResponder(d), nil
}

func (d *Driver) OnSessionReset(sessionKey string) {
	d.broker.ClearSession(sessionKey)
}

func (d *Driver) AttachStateStore(st *channel.StateStore) {
	d.broker.AttachStateStore(st)
}

// ToolsForTurn exposes channel__send_file and channel__send_image which emit file_delivered events.
func (d *Driver) ToolsForTurn(_ channel.InboundMessage, resp channel.TurnResponder) []tools.Tool {
	hr, ok := resp.(fileEventEmitter)
	if !ok {
		return nil
	}
	return channel.BuildCommonTools(channel.CommonToolHandlers{
		FileSender:  &httpFileSender{emit: hr, kind: "file"},
		ImageSender: &httpFileSender{emit: hr, kind: "image"},
	})
}

// RegisterHTTP mounts the channel's REST and SSE routes onto mux.
func (d *Driver) RegisterHTTP(mux *http.ServeMux) {
	prefix := d.cfg.EffectivePathPrefix()
	mux.HandleFunc(prefix+"/turns", d.withAuth(d.handleTurns))
	mux.HandleFunc(prefix+"/runs/", d.withAuth(d.handleRuns))
	mux.HandleFunc(prefix+"/files", d.withAuth(d.handleFiles))
	mux.HandleFunc(prefix+"/threads/reset", d.withAuth(d.handleResetThread))
}

func (d *Driver) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimSpace(d.cfg.AuthToken)
		rawTok := strings.TrimSpace(d.cfg.RawAuthToken)
		// Fail closed if auth_token was configured (e.g. via ${ENV_VAR}) but resolved to empty.
		if tok == "" && rawTok != "" {
			writeJSONError(w, http.StatusServiceUnavailable, "channel auth_token is unresolved; refusing request")
			return
		}
		if tok != "" {
			got, ok := parseBearerToken(r.Header.Get("Authorization"))
			if !ok {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeJSONError(w, http.StatusUnauthorized, "missing bearer token")
				return
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeJSONError(w, http.StatusUnauthorized, "invalid bearer token")
				return
			}
		}
		next(w, r)
	}
}

func parseBearerToken(header string) (string, bool) {
	auth := strings.TrimSpace(header)
	if len(auth) < 7 || !strings.EqualFold(auth[:6], "bearer") || (auth[6] != ' ' && auth[6] != '\t') {
		return "", false
	}
	tok := strings.TrimSpace(auth[7:])
	if tok == "" {
		return "", false
	}
	return tok, true
}

type turnRequestBody struct {
	User      string `json:"user"`
	ThreadKey string `json:"thread_key"`
	ChatID    string `json:"chat_id"`
	IsGroup   bool   `json:"is_group"`
	Text      string `json:"text"`
	Thinking  string `json:"thinking"`
	Approval  string `json:"approval"`
	Stream    *bool  `json:"stream"`
	Images    []struct {
		Filename string `json:"filename"`
		MIMEType string `json:"mime_type"`
		Base64   string `json:"base64"`
	} `json:"images"`
}

func (d *Driver) handleTurns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost, "POST required")
		return
	}
	rt := d.getRuntime()
	if rt == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "runtime not attached")
		return
	}

	var body turnRequestBody
	if err := decodeJSONBody(w, r, maxTurnJSONBytes, &body); err != nil {
		writeDecodeError(w, err)
		return
	}

	user := strings.TrimSpace(body.User)
	if user == "" {
		user = defaultHTTPUser
	}
	chatID := strings.TrimSpace(body.ChatID)
	threadKey := strings.TrimSpace(body.ThreadKey)
	thinking := strings.TrimSpace(body.Thinking)
	approval := strings.TrimSpace(body.Approval)

	// Enforce channel ACLs upfront so unauthorized callers receive 403 rather than 200 empty.
	if !d.cfg.AllowsUser(user) {
		writeJSONError(w, http.StatusForbidden, "user is not permitted by channel policy")
		return
	}
	if body.IsGroup {
		if !d.cfg.AllowsChat(chatID) {
			writeJSONError(w, http.StatusForbidden, "chat is not permitted by channel policy")
			return
		}
		if d.cfg.EffectiveGroupPolicy() == config.GroupPolicyDisabled {
			writeJSONError(w, http.StatusForbidden, "group chats are disabled for this channel")
			return
		}
	}

	// Validate per-request overrides upfront (approval can only tighten, never escalate).
	if approval != "" {
		want := strings.ToLower(approval)
		wantRank, ok := approvalRank(want)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid approval override %q (expected readonly|ask|auto)", body.Approval))
			return
		}
		base := d.cfg.EffectiveApproval(body.IsGroup)
		baseRank, _ := approvalRank(base)
		if wantRank > baseRank {
			writeJSONError(w, http.StatusForbidden, fmt.Sprintf("cannot escalate approval mode from %q to %q", base, want))
			return
		}
		approval = want
	}
	if thinking != "" {
		if _, err := config.ParseThinkingEffort(thinking); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	if strings.TrimSpace(body.Text) == "" && len(body.Images) == 0 {
		writeJSONError(w, http.StatusBadRequest, "text or images is required")
		return
	}
	if len(body.Images) > maxImagesPerTurn {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("too many images (max %d)", maxImagesPerTurn))
		return
	}

	var (
		attachments     []channel.InboundAttachment
		totalImageBytes int
	)
	for i, img := range body.Images {
		b64 := strings.TrimSpace(img.Base64)
		if b64 == "" {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("images[%d]: base64 is required", i))
			return
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("images[%d]: invalid base64: %v", i, err))
			return
		}
		if len(raw) == 0 {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("images[%d]: empty image payload", i))
			return
		}
		if len(raw) > session.MaxAssetBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("images[%d] exceeds max size", i))
			return
		}
		totalImageBytes += len(raw)
		if totalImageBytes > session.MaxAssetBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "total images payload exceeds max allowed size")
			return
		}
		fname := strings.TrimSpace(img.Filename)
		if fname == "" {
			fname = fmt.Sprintf("image-%d.png", i+1)
		}
		attachments = append(attachments, channel.InboundAttachment{
			Kind:     "image",
			Filename: fname,
			MIMEType: strings.TrimSpace(img.MIMEType),
			Data:     raw,
		})
	}

	wantStream, err := d.negotiateStream(r, body.Stream)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	msg := channel.InboundMessage{
		ChannelName:      d.cfg.Name,
		ChannelType:      config.ChannelTypeHTTP,
		ChatID:           chatID,
		ThreadKey:        threadKey,
		IsGroup:          body.IsGroup,
		MentionedBot:     true,
		SenderID:         user,
		UserOverride:     user,
		Text:             body.Text,
		Attachments:      attachments,
		ReceivedAt:       time.Now().UTC(),
		ThinkingOverride: thinking,
		ApprovalOverride: approval,
	}

	if wantStream {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		turnCtx, turnCancel := context.WithCancel(r.Context())
		defer turnCancel()

		resp := &sseResponder{
			driver:     d,
			w:          w,
			flusher:    flusher,
			cancelTurn: turnCancel,
			starts:     make(map[string]time.Time),
		}
		stopHB := resp.startKeepalive(d.sseKeepalive)
		msg.ExplicitResponder = resp
		rt.HandleMessage(turnCtx, msg)
		stopHB()
		return
	}

	resp := newBufferedResponder(d)
	msg.ExplicitResponder = resp
	rt.HandleMessage(r.Context(), msg)

	resp.writeHTTPResponse(w)
}

func (d *Driver) negotiateStream(r *http.Request, bodyStream *bool) (bool, error) {
	if bodyStream != nil {
		return *bodyStream, nil
	}
	if qs := strings.TrimSpace(r.URL.Query().Get("stream")); qs != "" {
		switch strings.ToLower(qs) {
		case "true", "1":
			return true, nil
		case "false", "0":
			return false, nil
		default:
			return false, fmt.Errorf("invalid stream query parameter %q (expected true|false)", qs)
		}
	}
	accept := r.Header.Get("Accept")
	hasJSON := strings.Contains(accept, "application/json")
	hasSSE := strings.Contains(accept, "text/event-stream")
	if hasJSON && !hasSSE {
		return false, nil
	}
	if hasSSE && !hasJSON {
		return true, nil
	}
	return d.cfg.Streaming, nil
}

func (d *Driver) handleRuns(w http.ResponseWriter, r *http.Request) {
	prefix := d.cfg.EffectivePathPrefix() + "/runs/"
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSONError(w, http.StatusNotFound, "run id required")
		return
	}
	runID := parts[0]

	// DELETE /runs/{run_id} -> cancel active run
	if len(parts) == 1 {
		if r.Method != http.MethodDelete {
			writeMethodNotAllowed(w, http.MethodDelete, "DELETE required")
			return
		}
		rt := d.getRuntime()
		if rt == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "runtime not attached")
			return
		}
		if !rt.CancelRun(runID) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("active run %q not found", runID))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "canceled", "run_id": runID})
		return
	}

	// POST /runs/{run_id}/approvals/{approval_id}
	if len(parts) == 3 && parts[1] == "approvals" && parts[2] != "" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost, "POST required")
			return
		}
		approvalID := parts[2]
		var body struct {
			Decision string `json:"decision"`
			Operator string `json:"operator"`
		}
		if err := decodeJSONBody(w, r, maxSmallJSONBytes, &body); err != nil {
			writeDecodeError(w, err)
			return
		}
		dec, err := channel.ParseApprovalDecision(body.Decision)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		operator := strings.TrimSpace(body.Operator)
		// HTTP requests are already authenticated via Bearer token; enforce operator check when operator is provided.
		checkOp := operator != ""
		if _, err := d.broker.ResolveForRun(runID, approvalID, dec, operator, d.cfg, checkOp); err != nil {
			switch {
			case errors.Is(err, channel.ErrUnauthorizedApprover):
				writeJSONError(w, http.StatusForbidden, err.Error())
			case errors.Is(err, channel.ErrApprovalNotFound):
				writeJSONError(w, http.StatusNotFound, err.Error())
			default:
				writeJSONError(w, http.StatusBadRequest, err.Error())
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      "resolved",
			"run_id":      runID,
			"approval_id": approvalID,
			"decision":    string(dec),
		})
		return
	}

	writeJSONError(w, http.StatusNotFound, "unknown runs endpoint")
}

func (d *Driver) handleFiles(w http.ResponseWriter, r *http.Request) {
	rt := d.getRuntime()
	if rt == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "runtime not attached")
		return
	}

	switch r.Method {
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxUploadBodyBytes)
		if err := r.ParseMultipartForm(maxMultipartMem); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
				return
			}
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("parse multipart form: %v", err))
			return
		}
		defer func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}()

		user := strings.TrimSpace(r.FormValue("user"))
		if user == "" {
			writeJSONError(w, http.StatusBadRequest, "form field 'user' is required")
			return
		}
		if !d.cfg.AllowsUser(user) {
			writeJSONError(w, http.StatusForbidden, "user is not permitted by channel policy")
			return
		}
		userKey := session.SanitizeUserKey(user)

		file, hdr, err := r.FormFile("file")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("form field 'file' is required: %v", err))
			return
		}
		defer file.Close()

		data, err := io.ReadAll(io.LimitReader(file, session.MaxAssetBytes+1))
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "file exceeds maximum allowed size")
				return
			}
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("read upload: %v", err))
			return
		}
		if len(data) > session.MaxAssetBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "file exceeds maximum allowed size")
			return
		}

		uctx, err := session.ResolveUserContext(rt.Registry().RootDir, userKey)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		iso, err := sandbox.PrepareUser(rt.Registry().RootDir, uctx, rt.IsolationMode())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to prepare user workspace")
			return
		}
		sbFS, err := sandbox.OpenFS(uctx.WorkspaceDir, nil, iso.Cred)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to open user workspace")
			return
		}
		defer sbFS.Close()

		rel, err := sbFS.WriteInboundFile("inbox", hdr.Filename, data)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to save uploaded file")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"user": userKey,
			"path": rel,
			"size": len(data),
		})

	case http.MethodGet:
		user := strings.TrimSpace(r.URL.Query().Get("user"))
		relPath := strings.TrimSpace(r.URL.Query().Get("path"))
		if user == "" || relPath == "" {
			writeJSONError(w, http.StatusBadRequest, "query parameters 'user' and 'path' are required")
			return
		}
		if !d.cfg.AllowsUser(user) {
			writeJSONError(w, http.StatusForbidden, "user is not permitted by channel policy")
			return
		}
		clean := filepath.Clean(relPath)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			writeJSONError(w, http.StatusForbidden, "path must stay inside user workspace")
			return
		}

		userKey := session.SanitizeUserKey(user)
		uctx, exists, err := session.LookupUserContext(rt.Registry().RootDir, userKey)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid user")
			return
		}
		if !exists {
			writeJSONError(w, http.StatusNotFound, "file not found")
			return
		}

		sbFS, err := sandbox.OpenFS(uctx.WorkspaceDir, nil, sandbox.Credential{})
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeJSONError(w, http.StatusNotFound, "file not found")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "failed to open user workspace")
			return
		}
		defer sbFS.Close()

		data, err := sbFS.ReadFile(clean, session.MaxAssetBytes)
		if err != nil {
			status, msg := classifyFileReadError(err)
			writeJSONError(w, status, msg)
			return
		}
		mimeType := http.DetectContentType(data[:min(len(data), 512)])
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		cd := mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(clean)})
		if cd == "" {
			cd = "attachment"
		}
		w.Header().Set("Content-Disposition", cd)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	default:
		writeMethodNotAllowed(w, "GET, POST", "GET or POST required")
	}
}

func classifyFileReadError(err error) (int, string) {
	if errors.Is(err, os.ErrNotExist) {
		return http.StatusNotFound, "file not found"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "exceeds max size"):
		return http.StatusRequestEntityTooLarge, "file exceeds maximum allowed size"
	case errors.Is(err, os.ErrPermission) ||
		strings.Contains(msg, "access denied") ||
		strings.Contains(msg, "escapes") ||
		strings.Contains(msg, "outside"):
		return http.StatusForbidden, "path must stay inside user workspace"
	case strings.Contains(msg, "is a directory") || strings.Contains(msg, "not a regular file"):
		return http.StatusBadRequest, "path must refer to a regular file"
	default:
		return http.StatusNotFound, "file not found"
	}
}

func (d *Driver) handleResetThread(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost, "POST required")
		return
	}
	rt := d.getRuntime()
	if rt == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "runtime not attached")
		return
	}
	var body struct {
		User      string `json:"user"`
		ThreadKey string `json:"thread_key"`
	}
	if err := decodeJSONBody(w, r, maxSmallJSONBytes, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	user := strings.TrimSpace(body.User)
	if user == "" {
		user = defaultHTTPUser
	}
	if !d.cfg.AllowsUser(user) {
		writeJSONError(w, http.StatusForbidden, "user is not permitted by channel policy")
		return
	}
	userKey := session.SanitizeUserKey(user)
	sess, ag, m, err := rt.ResetChannelThread(d.cfg.Name, userKey, strings.TrimSpace(body.ThreadKey))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":       userKey,
		"thread_key": sess.Meta.ThreadKey,
		"session_id": sess.Meta.ID,
		"agent":      ag.Name,
		"model":      m.Name,
	})
}

func (d *Driver) getRuntime() *channel.Runtime {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.runtime
}

func approvalRank(mode string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case config.ChannelApprovalReadOnly:
		return 0, true
	case config.ChannelApprovalAsk:
		return 1, true
	case config.ChannelApprovalAuto:
		return 2, true
	default:
		return 0, false
	}
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return
	}
	writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
}

type deliveredFile struct {
	Kind     string `json:"kind"`
	Path     string `json:"path,omitempty"`
	Filename string `json:"filename"`
	MIMEType string `json:"mime_type"`
	Size     int    `json:"size"`
}

type fileEventEmitter interface {
	emitFileDelivered(f deliveredFile)
}

type httpFileSender struct {
	emit fileEventEmitter
	kind string
}

func (s *httpFileSender) SendFile(_ context.Context, filename string, data []byte, mimeType string) (string, error) {
	return s.SendFileWithPath(context.Background(), "", filename, data, mimeType)
}

func (s *httpFileSender) SendFileWithPath(_ context.Context, workspacePath, filename string, data []byte, mimeType string) (string, error) {
	s.emit.emitFileDelivered(deliveredFile{
		Kind:     s.kind,
		Path:     workspacePath,
		Filename: filename,
		MIMEType: mimeType,
		Size:     len(data),
	})
	return fmt.Sprintf("Delivered %s (%s, %d bytes) to HTTP client.", filename, mimeType, len(data)), nil
}

func (s *httpFileSender) SendImage(ctx context.Context, filename string, data []byte, mimeType string) (string, error) {
	return s.SendFile(ctx, filename, data, mimeType)
}

func (s *httpFileSender) SendImageWithPath(ctx context.Context, workspacePath, filename string, data []byte, mimeType string) (string, error) {
	return s.SendFileWithPath(ctx, workspacePath, filename, data, mimeType)
}

// sseResponder streams NDJSON SSE events to an HTTP response writer.
type sseResponder struct {
	driver       *Driver
	w            http.ResponseWriter
	flusher      http.Flusher
	cancelTurn   context.CancelFunc
	mu           sync.Mutex
	runID        string
	starts       map[string]time.Time
	sawTextDelta bool
	sawTurnEnd   bool
	closed       bool
}

func (r *sseResponder) startKeepalive(interval time.Duration) func() {
	if interval <= 0 {
		return func() {}
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				if !r.sendKeepalive() {
					return
				}
			}
		}
	}()
	return func() {
		close(stopCh)
		<-doneCh
	}
}

func (r *sseResponder) sendKeepalive() bool {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return false
	}
	_, err := io.WriteString(r.w, ": keepalive\n\n")
	if err != nil {
		r.closed = true
		cancel := r.cancelTurn
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return false
	}
	r.flusher.Flush()
	r.mu.Unlock()
	return true
}

func (r *sseResponder) send(event string, payload map[string]any) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	payload["type"] = event
	b, err := json.Marshal(payload)
	if err != nil {
		r.mu.Unlock()
		return
	}
	if _, err := fmt.Fprintf(r.w, "event: %s\ndata: %s\n\n", event, b); err != nil {
		r.closed = true
		cancel := r.cancelTurn
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	r.flusher.Flush()
	r.mu.Unlock()
}

func (r *sseResponder) OnRunStart(runID, user, sessionID, agentName, modelName string) {
	r.mu.Lock()
	r.runID = runID
	r.mu.Unlock()
	r.send("session", map[string]any{
		"run_id":     runID,
		"user":       user,
		"session_id": sessionID,
		"agent":      agentName,
		"model":      modelName,
	})
}

func (r *sseResponder) OnThinkingDelta(text string) {
	if text != "" {
		r.send("thinking_delta", map[string]any{"text": text})
	}
}

func (r *sseResponder) OnTextDelta(text string) {
	if text != "" {
		r.mu.Lock()
		r.sawTextDelta = true
		r.mu.Unlock()
		r.send("text_delta", map[string]any{"text": text})
	}
}

func (r *sseResponder) OnToolCallStart(id, name, summary string) {
	r.mu.Lock()
	r.starts[id] = time.Now()
	r.mu.Unlock()
	r.send("tool_start", map[string]any{"id": id, "name": name, "summary": summary})
}

func (r *sseResponder) OnToolCallResult(id, name string, res tools.Result) {
	var (
		durMs int64
		hadSt bool
	)
	r.mu.Lock()
	if st, ok := r.starts[id]; ok {
		durMs = time.Since(st).Milliseconds()
		delete(r.starts, id)
		hadSt = true
	}
	r.mu.Unlock()
	ev := map[string]any{
		"id":       id,
		"name":     name,
		"is_error": res.IsError,
		"summary":  tools.SummarizeParts(res.Parts, 140),
	}
	if hadSt {
		ev["duration_ms"] = durMs
	}
	r.send("tool_result", ev)
}

func (r *sseResponder) OnSubagentStart(targetAgent, task string, depth int) {
	r.send("subagent_start", map[string]any{"agent": targetAgent, "task": task, "depth": depth})
}

func (r *sseResponder) OnSubagentEnd(targetAgent string, err error) {
	ev := map[string]any{"agent": targetAgent}
	if err != nil {
		ev["error"] = err.Error()
	}
	r.send("subagent_end", ev)
}

func (r *sseResponder) OnUsage(u llm.Usage) {
	r.send("usage", map[string]any{"usage": u})
}

func (r *sseResponder) OnTurnEnd(stopReason string) {
	r.mu.Lock()
	r.sawTurnEnd = true
	r.mu.Unlock()
	r.send("turn_end", map[string]any{"stop_reason": stopReason})
}

func (r *sseResponder) emitFileDelivered(f deliveredFile) {
	ev := map[string]any{
		"kind":      f.Kind,
		"filename":  f.Filename,
		"mime_type": f.MIMEType,
		"size":      f.Size,
	}
	if f.Path != "" {
		ev["path"] = f.Path
	}
	r.send("file_delivered", ev)
}

func (r *sseResponder) currentRunID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runID
}

func (r *sseResponder) Approver(sessionKey, requesterID string, isGroup bool) tools.Approver {
	return &channel.BrokerApprover{
		Broker:      r.driver.broker,
		RunIDFunc:   r.currentRunID,
		SessionKey:  sessionKey,
		RequesterID: requesterID,
		IsGroup:     isGroup,
		Timeout:     r.driver.cfg.EffectiveApprovalTimeout(),
		SendPrompt: func(_ context.Context, p *channel.PendingApproval) error {
			r.send("approval_required", map[string]any{
				"run_id":      p.RunID,
				"approval_id": p.ID,
				"tool":        p.Request.ToolName,
				"summary":     p.Request.Summary,
				"detail":      p.Request.Detail,
			})
			return nil
		},
		OnTimeout: func(_ context.Context, p *channel.PendingApproval) {
			r.send("approval_timeout", map[string]any{
				"run_id":      p.RunID,
				"approval_id": p.ID,
				"tool":        p.Request.ToolName,
			})
		},
		OnCancel: func(_ context.Context, p *channel.PendingApproval) {
			r.send("approval_canceled", map[string]any{
				"run_id":      p.RunID,
				"approval_id": p.ID,
				"tool":        p.Request.ToolName,
			})
		},
	}
}

// UserApprovalRequester implements channel.UserApprovalCapableResponder for SSE streams,
// emitting an approval_required event targeted at the agent's approval_users and awaiting
// resolution via POST /runs/{run_id}/approvals/{approval_id}.
func (r *sseResponder) UserApprovalRequester(sessionKey, requesterID string, isGroup bool) tools.UserApprovalRequester {
	return &sseUserApprovalRequester{
		resp:        r,
		sessionKey:  sessionKey,
		requesterID: requesterID,
		isGroup:     isGroup,
	}
}

type sseUserApprovalRequester struct {
	resp        *sseResponder
	sessionKey  string
	requesterID string
	isGroup     bool
}

func (u *sseUserApprovalRequester) RequestUserApproval(ctx context.Context, req tools.UserApprovalRequest) (tools.UserApprovalResult, error) {
	r := u.resp
	p := r.driver.broker.RegisterUserApproval(r.currentRunID(), u.sessionKey, u.requesterID, u.isGroup, req)
	if len(p.AllowedApprovers) == 0 {
		r.driver.broker.Cancel(p.ID)
		return tools.UserApprovalResult{}, errors.New("no valid approval_users configured")
	}
	r.send("approval_required", map[string]any{
		"run_id":      p.RunID,
		"approval_id": p.ID,
		"kind":        string(channel.ApprovalKindAgent),
		"tool":        "request_approval",
		"title":       p.Title,
		"reason":      p.Reason,
		"details":     p.Details,
		"approvers":   p.AllowedApprovers,
		"requester":   u.requesterID,
		"agent":       p.AgentName,
		"summary":     p.Request.Summary,
		"detail":      p.Request.Detail,
	})
	decision, operatorID, err := r.driver.broker.Wait(ctx, p, r.driver.cfg.EffectiveApprovalTimeout())
	if err != nil {
		if errors.Is(err, channel.ErrApprovalTimeout) {
			r.send("approval_timeout", map[string]any{
				"run_id":      p.RunID,
				"approval_id": p.ID,
				"kind":        string(channel.ApprovalKindAgent),
				"tool":        "request_approval",
			})
			return tools.UserApprovalResult{Approved: false, Reason: "timed out"}, tools.ErrApprovalTimeout
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			r.send("approval_canceled", map[string]any{
				"run_id":      p.RunID,
				"approval_id": p.ID,
				"kind":        string(channel.ApprovalKindAgent),
				"tool":        "request_approval",
			})
		}
		return tools.UserApprovalResult{}, err
	}
	return tools.UserApprovalResult{
		Approved:   decision == channel.DecisionOnce || decision == channel.DecisionSession,
		ApproverID: operatorID,
	}, nil
}

func (r *sseResponder) Finish(_ context.Context, finalText string, turnErr error) error {
	if turnErr != nil {
		ev := map[string]any{"error": turnErr.Error()}
		if runID := r.currentRunID(); runID != "" {
			ev["run_id"] = runID
		}
		r.send("error", ev)
		return nil
	}
	r.mu.Lock()
	sawText := r.sawTextDelta
	sawEnd := r.sawTurnEnd
	hasRun := r.runID != ""
	r.mu.Unlock()

	if finalText != "" && !sawText {
		r.send("text_delta", map[string]any{"text": finalText})
	}
	if !sawEnd && (finalText != "" || !hasRun) {
		reason := "stop"
		if !hasRun {
			reason = "command"
		}
		r.send("turn_end", map[string]any{"stop_reason": reason})
	}
	return nil
}

// bufferedResponder collects a complete turn for non-streaming JSON responses.
type bufferedResponder struct {
	driver    *Driver
	mu        sync.Mutex
	runID     string
	user      string
	sessionID string
	agentName string
	modelName string
	finalText string
	buf       strings.Builder
	usage     llm.Usage
	files     []deliveredFile
	warnings  []string
	err       error
}

func newBufferedResponder(d *Driver) *bufferedResponder {
	return &bufferedResponder{
		driver: d,
		files:  []deliveredFile{},
	}
}

func (b *bufferedResponder) OnRunStart(runID, user, sessionID, agentName, modelName string) {
	b.mu.Lock()
	b.runID = runID
	b.user = user
	b.sessionID = sessionID
	b.agentName = agentName
	b.modelName = modelName
	b.mu.Unlock()
}

func (b *bufferedResponder) OnThinkingDelta(string) {}
func (b *bufferedResponder) OnTextDelta(text string) {
	if text != "" {
		b.mu.Lock()
		b.buf.WriteString(text)
		b.mu.Unlock()
	}
}
func (b *bufferedResponder) OnToolCallStart(string, string, string)        {}
func (b *bufferedResponder) OnToolCallResult(string, string, tools.Result) {}
func (b *bufferedResponder) OnSubagentStart(string, string, int)           {}
func (b *bufferedResponder) OnSubagentEnd(string, error)                   {}
func (b *bufferedResponder) OnTurnEnd(string)                              {}
func (b *bufferedResponder) OnUsage(u llm.Usage) {
	b.mu.Lock()
	b.usage.Add(u)
	b.mu.Unlock()
}
func (b *bufferedResponder) emitFileDelivered(f deliveredFile) {
	b.mu.Lock()
	b.files = append(b.files, f)
	b.mu.Unlock()
}
func (b *bufferedResponder) addWarning(w string) {
	b.mu.Lock()
	b.warnings = append(b.warnings, w)
	b.mu.Unlock()
}

// Approver allows previously sticky-approved session tools in non-streaming mode,
// while denying interactive approvals with an actionable warning returned to the caller.
func (b *bufferedResponder) Approver(sessionKey, _ string, _ bool) tools.Approver {
	return &nonStreamingApprover{
		broker:     b.driver.broker,
		sessionKey: sessionKey,
		resp:       b,
	}
}

type nonStreamingApprover struct {
	broker     *channel.ApprovalBroker
	sessionKey string
	resp       *bufferedResponder
}

func (a *nonStreamingApprover) Approve(_ context.Context, req tools.ApprovalRequest) (bool, error) {
	if a.broker != nil && a.broker.IsSessionAllowed(a.sessionKey, req.ToolName) {
		return true, nil
	}
	a.resp.addWarning(fmt.Sprintf("tool %q was denied: interactive approval (approval: ask) is unavailable in non-streaming JSON mode; use SSE streaming or configure approval: auto/readonly", req.ToolName))
	return false, nil
}

// UserApprovalRequester fails closed in non-streaming JSON mode because interactive
// approval_users callbacks require SSE streaming so callers receive the approval_id.
func (b *bufferedResponder) UserApprovalRequester(_, _ string, _ bool) tools.UserApprovalRequester {
	return &nonStreamingUserApprovalRequester{resp: b}
}

type nonStreamingUserApprovalRequester struct {
	resp *bufferedResponder
}

func (u *nonStreamingUserApprovalRequester) RequestUserApproval(_ context.Context, _ tools.UserApprovalRequest) (tools.UserApprovalResult, error) {
	msg := "interactive approval (request_approval) is unavailable in non-streaming JSON mode; use SSE streaming (stream: true) so approvers can resolve the pending approval"
	u.resp.addWarning(msg)
	return tools.UserApprovalResult{}, errors.New(msg)
}

func (b *bufferedResponder) Finish(_ context.Context, finalText string, turnErr error) error {
	b.mu.Lock()
	if finalText == "" {
		finalText = b.buf.String()
	}
	b.finalText = finalText
	b.err = turnErr
	b.mu.Unlock()
	return nil
}

func (b *bufferedResponder) writeHTTPResponse(w http.ResponseWriter) {
	b.mu.Lock()
	files := b.files
	if files == nil {
		files = []deliveredFile{}
	}
	payload := map[string]any{
		"run_id":     b.runID,
		"user":       b.user,
		"session_id": b.sessionID,
		"agent":      b.agentName,
		"model":      b.modelName,
		"text":       b.finalText,
		"files":      files,
		"usage":      b.usage,
	}
	if len(b.warnings) > 0 {
		payload["warnings"] = b.warnings
	}
	err := b.err
	b.mu.Unlock()

	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, channel.ErrAccessDenied):
			status = http.StatusForbidden
		case errors.Is(err, context.Canceled):
			status = http.StatusConflict
			payload["canceled"] = true
		case errors.Is(err, context.DeadlineExceeded):
			status = http.StatusRequestTimeout
		}
		payload["error"] = err.Error()
		writeJSON(w, status, payload)
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func writeMethodNotAllowed(w http.ResponseWriter, allow, msg string) {
	w.Header().Set("Allow", allow)
	writeJSONError(w, http.StatusMethodNotAllowed, msg)
}
