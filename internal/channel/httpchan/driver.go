package httpchan

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// Driver implements the generic HTTP + SSE channel (`type: http`).
// It exposes a channel-agnostic REST/SSE API for web UIs, custom gateways, and automation.
type Driver struct {
	cfg     *config.ChannelConfig
	runtime *channel.Runtime
	broker  *channel.ApprovalBroker
	mu      sync.Mutex
	onMsg   func(context.Context, channel.InboundMessage)
}

// New creates a new generic HTTP/SSE channel Driver.
// AttachRuntime must be called before serving HTTP requests (handled automatically by serve setup).
func New(cfg *config.ChannelConfig) *Driver {
	return &Driver{
		cfg:    cfg,
		broker: channel.NewApprovalBroker(),
	}
}

// AttachRuntime connects the driver to the active Runtime for synchronous SSE streaming,
// cancellation, and sandboxed file upload/download endpoints.
func (d *Driver) AttachRuntime(rt *channel.Runtime) {
	d.mu.Lock()
	d.runtime = rt
	d.mu.Unlock()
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

func (d *Driver) Start(ctx context.Context, onMessage func(context.Context, channel.InboundMessage)) error {
	d.mu.Lock()
	d.onMsg = onMessage
	d.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (d *Driver) NewResponder(_ context.Context, _ channel.InboundMessage) (channel.TurnResponder, error) {
	return &bufferedResponder{driver: d}, nil
}

func (d *Driver) OnSessionReset(sessionKey string) {
	d.broker.ClearSession(sessionKey)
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
		if tok := strings.TrimSpace(d.cfg.AuthToken); tok != "" {
			auth := strings.TrimSpace(r.Header.Get("Authorization"))
			const bearer = "Bearer "
			if !strings.HasPrefix(auth, bearer) {
				writeJSONError(w, http.StatusUnauthorized, "missing bearer token")
				return
			}
			got := strings.TrimSpace(auth[len(bearer):])
			if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
				writeJSONError(w, http.StatusUnauthorized, "invalid bearer token")
				return
			}
		}
		next(w, r)
	}
}

type turnRequestBody struct {
	User      string `json:"user"`
	ThreadKey string `json:"thread_key"`
	ChatID    string `json:"chat_id"`
	IsGroup   bool   `json:"is_group"`
	Text      string `json:"text"`
	Agent     string `json:"agent"`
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
		writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	rt := d.getRuntime()
	if rt == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "runtime not attached")
		return
	}

	var body turnRequestBody
	if err := json.NewDecoder(io.LimitReader(r.Body, session.MaxAssetBytes+1024*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if strings.TrimSpace(body.User) == "" {
		body.User = "http_user"
	}
	if strings.TrimSpace(body.Text) == "" && len(body.Images) == 0 {
		writeJSONError(w, http.StatusBadRequest, "text or images is required")
		return
	}

	var attachments []channel.InboundAttachment
	for i, img := range body.Images {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(img.Base64))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("images[%d]: invalid base64: %v", i, err))
			return
		}
		if len(raw) > session.MaxAssetBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("images[%d] exceeds max size", i))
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

	wantStream := d.cfg.Streaming
	if body.Stream != nil {
		wantStream = *body.Stream
	} else if r.URL.Query().Get("stream") == "false" {
		wantStream = false
	} else if accept := r.Header.Get("Accept"); strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/event-stream") {
		wantStream = false
	}

	msg := channel.InboundMessage{
		ChannelName:      d.cfg.Name,
		ChannelType:      config.ChannelTypeHTTP,
		ChatID:           body.ChatID,
		ThreadKey:        body.ThreadKey,
		IsGroup:          body.IsGroup,
		MentionedBot:     true,
		SenderID:         body.User,
		UserOverride:     body.User,
		Text:             body.Text,
		Attachments:      attachments,
		ReceivedAt:       time.Now().UTC(),
		AgentOverride:    body.Agent,
		ThinkingOverride: body.Thinking,
		ApprovalOverride: body.Approval,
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
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		resp := &sseResponder{
			driver:  d,
			w:       w,
			flusher: flusher,
			starts:  make(map[string]time.Time),
		}
		msg.ExplicitResponder = resp
		rt.HandleMessage(r.Context(), msg)
		return
	}

	resp := &bufferedResponder{driver: d}
	msg.ExplicitResponder = resp
	rt.HandleMessage(r.Context(), msg)

	w.Header().Set("Content-Type", "application/json")
	if resp.err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"run_id":     resp.runID,
			"session_id": resp.sessionID,
			"error":      resp.err.Error(),
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"run_id":     resp.runID,
		"user":       resp.user,
		"session_id": resp.sessionID,
		"agent":      resp.agentName,
		"model":      resp.modelName,
		"text":       resp.finalText,
		"files":      resp.files,
		"usage":      resp.usage,
	})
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
	if len(parts) == 1 && r.Method == http.MethodDelete {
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
	if len(parts) == 3 && parts[1] == "approvals" && r.Method == http.MethodPost {
		approvalID := parts[2]
		var body struct {
			Decision string `json:"decision"`
			Operator string `json:"operator"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
			return
		}
		dec, err := channel.ParseApprovalDecision(body.Decision)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		// HTTP requests are already authenticated via Bearer token; skip operator mismatch check unless operator provided.
		checkOp := strings.TrimSpace(body.Operator) != ""
		if _, err := d.broker.Resolve(approvalID, dec, strings.TrimSpace(body.Operator), d.cfg, checkOp); err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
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
		if err := r.ParseMultipartForm(session.MaxAssetBytes + 1024*1024); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("parse multipart form: %v", err))
			return
		}
		user := strings.TrimSpace(r.FormValue("user"))
		if user == "" {
			writeJSONError(w, http.StatusBadRequest, "form field 'user' is required")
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
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		sbFS, err := sandbox.OpenFS(uctx.WorkspaceDir, nil, iso.Cred)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer sbFS.Close()

		rel, err := sbFS.WriteInboundFile("inbox", hdr.Filename, data)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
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
		userKey := session.SanitizeUserKey(user)
		uctx, err := session.ResolveUserContext(rt.Registry().RootDir, userKey)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		sbFS, err := sandbox.OpenFS(uctx.WorkspaceDir, nil, sandbox.Credential{})
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer sbFS.Close()

		clean := filepath.Clean(relPath)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			writeJSONError(w, http.StatusForbidden, "path must stay inside user workspace")
			return
		}
		data, err := sbFS.ReadFile(clean, session.MaxAssetBytes)
		if err != nil {
			if errors.Is(err, http.ErrAbortHandler) {
				return
			}
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		mimeType := http.DetectContentType(data[:min(len(data), 512)])
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(clean)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "GET or POST required")
	}
}

func (d *Driver) handleResetThread(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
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
		Agent     string `json:"agent"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	userKey := session.SanitizeUserKey(body.User)
	if body.User == "" {
		userKey = session.SanitizeUserKey("http_user")
	}
	threadKey := strings.TrimSpace(body.ThreadKey)
	if threadKey == "" {
		threadKey = "default"
	}
	uctx, err := session.ResolveUserContext(rt.Registry().RootDir, userKey)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ag, err := rt.Registry().ResolveAgent(body.Agent)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	m, err := rt.Registry().ResolveModel(ag)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, err := rt.Store().ResetThread(uctx, d.cfg.Name, threadKey, ag.Name, m.Name)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	d.broker.ClearSession(userKey + "\x00" + d.cfg.Name + "\x00" + threadKey)
	writeJSON(w, http.StatusOK, map[string]any{
		"user":       userKey,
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

type deliveredFile struct {
	Kind     string `json:"kind"`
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
	s.emit.emitFileDelivered(deliveredFile{Kind: s.kind, Filename: filename, MIMEType: mimeType, Size: len(data)})
	return fmt.Sprintf("Delivered %s (%s, %d bytes) to HTTP client.", filename, mimeType, len(data)), nil
}

func (s *httpFileSender) SendImage(ctx context.Context, filename string, data []byte, mimeType string) (string, error) {
	return s.SendFile(ctx, filename, data, mimeType)
}

// sseResponder streams NDJSON SSE events to an HTTP response writer.
type sseResponder struct {
	driver  *Driver
	w       http.ResponseWriter
	flusher http.Flusher
	mu      sync.Mutex
	runID   string
	starts  map[string]time.Time
}

func (r *sseResponder) send(event string, payload map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	payload["type"] = event
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	fmt.Fprintf(r.w, "event: %s\ndata: %s\n\n", event, b)
	r.flusher.Flush()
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
	var durMs int64
	r.mu.Lock()
	if st, ok := r.starts[id]; ok {
		durMs = time.Since(st).Milliseconds()
		delete(r.starts, id)
	}
	r.mu.Unlock()
	ev := map[string]any{
		"id":       id,
		"name":     name,
		"is_error": res.IsError,
		"summary":  tools.SummarizeParts(res.Parts, 140),
	}
	if durMs > 0 {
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
	r.send("turn_end", map[string]any{"stop_reason": stopReason})
}

func (r *sseResponder) emitFileDelivered(f deliveredFile) {
	r.send("file_delivered", map[string]any{
		"kind":      f.Kind,
		"filename":  f.Filename,
		"mime_type": f.MIMEType,
		"size":      f.Size,
	})
}

func (r *sseResponder) Approver(sessionKey, requesterID string, isGroup bool) tools.Approver {
	return &channel.BrokerApprover{
		Broker:      r.driver.broker,
		SessionKey:  sessionKey,
		RequesterID: requesterID,
		IsGroup:     isGroup,
		Timeout:     r.driver.cfg.EffectiveApprovalTimeout(),
		SendPrompt: func(_ context.Context, p *channel.PendingApproval) error {
			r.mu.Lock()
			runID := r.runID
			r.mu.Unlock()
			r.send("approval_required", map[string]any{
				"run_id":      runID,
				"approval_id": p.ID,
				"tool":        p.Request.ToolName,
				"summary":     p.Request.Summary,
				"detail":      p.Request.Detail,
			})
			return nil
		},
	}
}

func (r *sseResponder) Finish(_ context.Context, finalText string, turnErr error) error {
	if turnErr != nil {
		r.send("error", map[string]any{"error": turnErr.Error()})
		return nil
	}
	if finalText != "" {
		// Emit final text for slash commands that bypass LLM streaming.
		r.mu.Lock()
		hasRun := r.runID != ""
		r.mu.Unlock()
		if !hasRun {
			r.send("text_delta", map[string]any{"text": finalText})
			r.send("turn_end", map[string]any{"stop_reason": "command"})
		}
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
	usage     llm.Usage
	files     []deliveredFile
	err       error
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
func (b *bufferedResponder) OnThinkingDelta(string)                        {}
func (b *bufferedResponder) OnTextDelta(string)                            {}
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
func (b *bufferedResponder) Finish(_ context.Context, finalText string, turnErr error) error {
	b.mu.Lock()
	b.finalText = finalText
	b.err = turnErr
	b.mu.Unlock()
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
