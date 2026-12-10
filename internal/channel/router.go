package channel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/mcp"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

// RuntimeOptions configures the multi-channel daemon Runtime.
type RuntimeOptions struct {
	Registry        *config.Registry
	Drivers         []Driver
	HTTPClient      *http.Client
	ProviderFactory agent.ProviderFactory
	IsolationMode   sandbox.Mode
	ListenAddr      string // e.g. ":8080"; if empty, HTTP server starts only when needed
	Version         string
	Log             io.Writer
}

type activeRun struct {
	id         string
	user       string
	threadKey  string
	cancel     context.CancelFunc
	startedAt  time.Time
}

// Runtime coordinates multiple built-in channel Drivers, shared HTTP routing,
// per-user/group isolation, thread-to-session bindings, slash commands, and MCP pooling.
type Runtime struct {
	reg           *config.Registry
	drivers       map[string]Driver
	driverOrder   []string
	store         *session.Store
	mcpMgr        *mcp.Manager
	runner        *agent.Runner
	isolationMode sandbox.Mode
	listenAddr    string
	logOut        io.Writer

	mu          sync.Mutex
	threadLocks map[string]*sync.Mutex // user\x00channel\x00threadKey -> lock
	activeByKey map[string]*activeRun  // user\x00channel\x00threadKey -> current running turn
	activeByID  map[string]*activeRun  // runID -> current running turn
	dedup       map[string]time.Time   // channel\x00msgID -> seenAt
	httpSrv     *http.Server
	httpAddr    string
	wg          sync.WaitGroup
}

// NewRuntime initializes a channel Runtime ready to Start.
func NewRuntime(opts RuntimeOptions) (*Runtime, error) {
	if opts.Registry == nil {
		return nil, errors.New("config registry is required")
	}
	store := session.NewStore(opts.Registry.RootDir)
	mcpMgr := mcp.NewManager(opts.HTTPClient, opts.Version)
	runner := &agent.Runner{
		Registry:        opts.Registry,
		Store:           store,
		Tools:           tools.DefaultRegistry(),
		HTTPClient:      opts.HTTPClient,
		ProviderFactory: opts.ProviderFactory,
		MCPManager:      mcpMgr,
	}

	rt := &Runtime{
		reg:           opts.Registry,
		drivers:       make(map[string]Driver, len(opts.Drivers)),
		store:         store,
		mcpMgr:        mcpMgr,
		runner:        runner,
		isolationMode: opts.IsolationMode,
		listenAddr:    strings.TrimSpace(opts.ListenAddr),
		logOut:        opts.Log,
		threadLocks:   make(map[string]*sync.Mutex),
		activeByKey:   make(map[string]*activeRun),
		activeByID:    make(map[string]*activeRun),
		dedup:         make(map[string]time.Time),
	}
	for _, d := range opts.Drivers {
		if d == nil {
			continue
		}
		rt.drivers[d.Name()] = d
		rt.driverOrder = append(rt.driverOrder, d.Name())
	}
	return rt, nil
}

// Store returns the Runtime's session store (used by HTTP channel helpers).
func (rt *Runtime) Store() *session.Store { return rt.store }

// Registry returns the Runtime's configuration registry.
func (rt *Runtime) Registry() *config.Registry { return rt.reg }

// IsolationMode returns the configured sandbox isolation mode.
func (rt *Runtime) IsolationMode() sandbox.Mode { return rt.isolationMode }

// HTTPAddr returns the bound HTTP listen address after Start (empty if HTTP server is not running).
func (rt *Runtime) HTTPAddr() string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.httpAddr
}

// CancelRun cancels an active in-flight turn by run ID.
func (rt *Runtime) CancelRun(runID string) bool {
	rt.mu.Lock()
	ar, ok := rt.activeByID[runID]
	rt.mu.Unlock()
	if !ok || ar == nil {
		return false
	}
	ar.cancel()
	return true
}

// Start launches all drivers and (when needed) the shared HTTP server, blocking until ctx
// is canceled or a fatal startup error occurs. On exit it drains active turns and closes resources.
func (rt *Runtime) Start(ctx context.Context) error {
	if len(rt.driverOrder) == 0 {
		return errors.New("no enabled channels configured in ./channels/")
	}

	// Harden weft root once upfront when Linux multi-UID isolation is active/strict.
	if rt.isolationMode != sandbox.ModeOff {
		supported, reason := sandbox.SupportsUIDIsolation()
		if rt.isolationMode == sandbox.ModeStrict && !supported {
			return fmt.Errorf("strict user isolation unavailable: %s", reason)
		}
		if supported {
			if err := sandbox.HardenRoot(rt.reg.RootDir); err != nil {
				return fmt.Errorf("harden weft root: %w", err)
			}
		}
	}

	// Build shared HTTP mux and see whether any driver registers HTTP routes.
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})

	needsHTTP := rt.listenAddr != ""
	for _, name := range rt.driverOrder {
		d := rt.drivers[name]
		cfg := d.Config()
		if cfg != nil && (cfg.Type == config.ChannelTypeHTTP || cfg.Type == config.ChannelTypeWeCom || (cfg.Type == config.ChannelTypeFeishu && cfg.EffectiveMode() == config.ChannelModeWebhook)) {
			needsHTTP = true
		}
		d.RegisterHTTP(mux)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, len(rt.driverOrder)+1)

	if needsHTTP {
		addr := rt.listenAddr
		if addr == "" {
			addr = ":8080"
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", addr, err)
		}
		srv := &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 15 * time.Second,
		}
		rt.mu.Lock()
		rt.httpSrv = srv
		rt.httpAddr = ln.Addr().String()
		rt.mu.Unlock()
		rt.logf("[serve] HTTP server listening on %s", ln.Addr().String())
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("http server: %w", err)
			}
		}()
	}

	for _, name := range rt.driverOrder {
		drv := rt.drivers[name]
		rt.logf("[channel:%s] starting (%s)", drv.Name(), drv.Config().TargetSummary())
		go func(d Driver) {
			if err := d.Start(runCtx, func(msgCtx context.Context, msg InboundMessage) {
				rt.DispatchAsync(runCtx, msgCtx, msg)
			}); err != nil && runCtx.Err() == nil {
				errCh <- fmt.Errorf("channel %q: %w", d.Name(), err)
			}
		}(drv)
	}

	var firstErr error
	select {
	case <-ctx.Done():
	case err := <-errCh:
		firstErr = err
		cancel()
	}

	// Graceful shutdown: stop HTTP listener, close drivers, drain turns, close MCP pools.
	rt.mu.Lock()
	srv := rt.httpSrv
	rt.mu.Unlock()
	if srv != nil {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(shutCtx)
		shutCancel()
	}
	for _, name := range rt.driverOrder {
		_ = rt.drivers[name].Close()
	}
	cancel()
	rt.wg.Wait()
	_ = rt.mcpMgr.Close()
	return firstErr
}

// DispatchAsync spawns a tracked goroutine to process an inbound message.
func (rt *Runtime) DispatchAsync(parentCtx, msgCtx context.Context, msg InboundMessage) {
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		useCtx := parentCtx
		if msgCtx != nil && msgCtx.Err() == nil {
			// Tie to parent shutdown while honoring request-scoped cancellation when provided.
			var cancel context.CancelFunc
			useCtx, cancel = mergeContexts(parentCtx, msgCtx)
			defer cancel()
		}
		rt.HandleMessage(useCtx, msg)
	}()
}

// HandleMessage executes the full inbound pipeline synchronously for one message.
// Exposed publicly for HTTP synchronous/SSE turns and unit tests.
func (rt *Runtime) HandleMessage(ctx context.Context, msg InboundMessage) {
	drv, ok := rt.drivers[msg.ChannelName]
	if !ok {
		rt.logf("[channel:%s] unknown channel driver", msg.ChannelName)
		return
	}
	cfg := drv.Config()

	// 1. Deduplication for callback retries.
	if msg.MessageID != "" && !rt.markSeen(msg.ChannelName, msg.MessageID) {
		return
	}

	// 2. Access control & group policy.
	if msg.SenderID != "" && !cfg.AllowsUser(msg.SenderID) {
		return
	}
	if msg.IsGroup {
		if msg.ChatID != "" && !cfg.AllowsChat(msg.ChatID) {
			return
		}
		switch cfg.EffectiveGroupPolicy() {
		case config.GroupPolicyDisabled:
			return
		case config.GroupPolicyMention:
			if !msg.MentionedBot {
				return
			}
		}
	}

	// 3. Resolve user principal and thread key.
	userKey := rt.resolveUserKey(cfg, msg)
	threadKey := rt.resolveThreadKey(cfg, msg)
	lockKey := userKey + "\x00" + cfg.Name + "\x00" + threadKey

	trimmed := strings.TrimSpace(msg.Text)

	// 4. Handle /stop immediately WITHOUT waiting on the per-thread lock!
	if strings.EqualFold(trimmed, "/stop") || strings.EqualFold(trimmed, "/cancel") {
		stopped := rt.cancelActiveByKey(lockKey)
		resp, err := rt.getResponder(ctx, drv, msg)
		if err == nil && resp != nil {
			if stopped {
				_ = resp.Finish(ctx, "Stopped the current run.", nil)
			} else {
				_ = resp.Finish(ctx, "No active run to stop.", nil)
			}
		}
		return
	}

	// 5. Serialize turns per (user, channel, threadKey).
	tLock := rt.lockForThread(lockKey)
	tLock.Lock()
	defer tLock.Unlock()

	resp, err := rt.getResponder(ctx, drv, msg)
	if err != nil {
		rt.logf("[channel:%s] create responder: %v", cfg.Name, err)
		return
	}

	uctx, err := session.ResolveUserContext(rt.reg.RootDir, userKey)
	if err != nil {
		_ = resp.Finish(ctx, "", fmt.Errorf("resolve user context: %w", err))
		return
	}
	iso, err := sandbox.PrepareUser(rt.reg.RootDir, uctx, rt.isolationMode)
	if err != nil {
		_ = resp.Finish(ctx, "", fmt.Errorf("prepare user isolation: %w", err))
		return
	}

	defaultAgentName := cfg.EffectiveAgent(msg.IsGroup)
	if msg.AgentOverride != "" {
		defaultAgentName = msg.AgentOverride
	}
	ag, err := rt.reg.ResolveAgent(defaultAgentName)
	if err != nil {
		_ = resp.Finish(ctx, "", err)
		return
	}
	model, err := rt.reg.ResolveModel(ag)
	if err != nil {
		_ = resp.Finish(ctx, "", err)
		return
	}

	// 6. Handle built-in slash commands before invoking the LLM.
	if strings.HasPrefix(trimmed, "/") && len(msg.Attachments) == 0 {
		if handled, reply, cmdErr := rt.handleSlashCommand(drv, uctx, cfg, threadKey, lockKey, trimmed, ag, model); handled {
			_ = resp.Finish(ctx, reply, cmdErr)
			return
		}
	}

	// 7. Resolve or create thread-bound session.
	sess, _, err := rt.store.ResolveOrCreateThread(uctx, cfg.Name, threadKey, ag.Name, model.Name)
	if err != nil {
		_ = resp.Finish(ctx, "", fmt.Errorf("resolve session: %w", err))
		return
	}

	// Honor previously switched session agent unless an explicit per-request override was given.
	if msg.AgentOverride == "" && sess.Meta.Agent != "" && sess.Meta.Agent != ag.Name {
		if restored, rerr := rt.reg.ResolveAgent(sess.Meta.Agent); rerr == nil {
			if rm, merr := rt.reg.ResolveModel(restored); merr == nil {
				ag = restored
				model = rm
			}
		}
	}

	// 8. Stage inbound attachments safely via sandbox.FS.
	var (
		stagedFiles []string
		attachNotes []string
		imageParts  []llm.ContentPart
	)
	if len(msg.Attachments) > 0 {
		sbFS, err := sandbox.OpenFS(uctx.WorkspaceDir, nil, iso.Cred)
		if err != nil {
			_ = resp.Finish(ctx, "", fmt.Errorf("open workspace sandbox: %w", err))
			return
		}
		for _, att := range msg.Attachments {
			if len(att.Data) == 0 {
				continue
			}
			if att.Kind == "image" && model.Vision {
				mimeType := att.MIMEType
				if mimeType == "" {
					mimeType = http.DetectContentType(att.Data[:min(len(att.Data), 512)])
				}
				if strings.HasPrefix(mimeType, "image/") {
					imageParts = append(imageParts, llm.ImagePart(mimeType, att.Data, att.Filename))
					continue
				}
			}
			rel, werr := sbFS.WriteInboundFile("inbox", att.Filename, att.Data)
			if werr != nil {
				attachNotes = append(attachNotes, fmt.Sprintf("Failed to stage attachment %q: %v", att.Filename, werr))
				continue
			}
			stagedFiles = append(stagedFiles, rel)
			if att.Kind == "image" && !model.Vision {
				attachNotes = append(attachNotes, fmt.Sprintf("Image %q saved to %s (active model %q has vision: false)", att.Filename, rel, model.Name))
			}
		}
		_ = sbFS.Close()
	}

	userText := FormatInboundUserText(msg, stagedFiles, attachNotes)
	var userParts []llm.ContentPart
	if userText != "" {
		userParts = append(userParts, llm.TextPart(userText))
	}
	userParts = append(userParts, imageParts...)
	if len(userParts) == 0 {
		_ = resp.Finish(ctx, "", errors.New("empty message"))
		return
	}

	// 9. Collect dynamic channel-provided tools & stable <channel_context>.
	var extraTools []tools.Tool
	if tp, ok := drv.(ToolProvider); ok {
		extraTools = tp.ToolsForTurn(msg, resp)
	}
	var allowedChannelTools []tools.Tool
	for _, ct := range extraTools {
		if ct != nil && ag.AllowsTool(ct.Name()) {
			allowedChannelTools = append(allowedChannelTools, ct)
		}
	}
	chContext := BuildChannelContext(cfg, drv.Capabilities(), msg.IsGroup, allowedChannelTools)

	// 10. Resolve approval policy, approver, and optional thinking override.
	approvalMode := tools.ApprovalMode(cfg.EffectiveApproval(msg.IsGroup))
	if msg.ApprovalOverride != "" {
		switch tools.ApprovalMode(strings.ToLower(strings.TrimSpace(msg.ApprovalOverride))) {
		case tools.ApprovalAsk, tools.ApprovalAuto, tools.ApprovalReadOnly:
			approvalMode = tools.ApprovalMode(strings.ToLower(strings.TrimSpace(msg.ApprovalOverride)))
		}
	}
	var approver tools.Approver = tools.StaticApprover{Allow: false}
	if ar, ok := resp.(ApprovalCapableResponder); ok {
		if a := ar.Approver(lockKey, msg.SenderID, msg.IsGroup); a != nil {
			approver = a
		}
	}

	var thinkingOverride *config.ThinkingConfig
	if strings.TrimSpace(msg.ThinkingOverride) != "" {
		if tc, perr := config.ParseThinkingEffort(msg.ThinkingOverride); perr == nil {
			thinkingOverride = &tc
		}
	}

	// 11. Track active run for /stop and HTTP DELETE cancellation.
	turnCtx, turnCancel := context.WithCancel(ctx)
	runID := generateRunID()
	ar := &activeRun{
		id:        runID,
		user:      userKey,
		threadKey: threadKey,
		cancel:    turnCancel,
		startedAt: time.Now(),
	}
	rt.registerRun(lockKey, ar)
	defer func() {
		rt.unregisterRun(lockKey, runID)
		turnCancel()
	}()

	if sr, ok := resp.(SessionAwareResponder); ok {
		sr.OnRunStart(runID, uctx.User, sess.Meta.ID, ag.Name, model.Name)
	}

	res, turnErr := rt.runner.RunTurn(turnCtx, agent.TurnRequest{
		Session:          sess,
		UserContext:      uctx,
		Agent:            ag,
		Model:            model,
		ThinkingOverride: thinkingOverride,
		UserParts:        userParts,
		ExtraTools:       extraTools,
		ChannelContext:   chContext,
		Observer:         resp,
		Approver:         approver,
		ApprovalMode:     approvalMode,
		Isolation:        iso,
	})

	finalText := ""
	if res != nil {
		finalText = res.FinalMessage.TextContent()
	}
	if ferr := resp.Finish(ctx, finalText, turnErr); ferr != nil {
		rt.logf("[channel:%s] responder finish error: %v", cfg.Name, ferr)
	}
}

func (rt *Runtime) handleSlashCommand(
	drv Driver,
	uctx *session.UserContext,
	cfg *config.ChannelConfig,
	threadKey, lockKey, line string,
	ag *config.AgentConfig,
	model *config.ModelConfig,
) (handled bool, reply string, err error) {
	cmd, rest, _ := strings.Cut(line, " ")
	cmd = strings.ToLower(strings.TrimSpace(cmd))
	rest = strings.TrimSpace(rest)

	switch cmd {
	case "/new", "/reset", "/clear":
		if prevID, ok := rt.store.LookupThreadSessionID(uctx, cfg.Name, threadKey); ok {
			_ = rt.mcpMgr.CloseSession(uctx.User, prevID)
		}
		if rl, ok := drv.(SessionResetListener); ok {
			rl.OnSessionReset(lockKey)
		}
		sess, err := rt.store.ResetThread(uctx, cfg.Name, threadKey, ag.Name, model.Name)
		if err != nil {
			return true, "", err
		}
		return true, fmt.Sprintf("Started a new session (`%s`, agent=`%s`, model=`%s`).", sess.Meta.ID, ag.Name, model.Name), nil

	case "/agent":
		sess, _, err := rt.store.ResolveOrCreateThread(uctx, cfg.Name, threadKey, ag.Name, model.Name)
		if err != nil {
			return true, "", err
		}
		if rest == "" {
			return true, fmt.Sprintf("Active agent: `%s` (model=`%s`)\nAvailable: %s", sess.Meta.Agent, sess.Meta.Model, strings.Join(rt.reg.AgentNames(), ", ")), nil
		}
		targetAg, err := rt.reg.ResolveAgent(rest)
		if err != nil {
			return true, "", err
		}
		targetModel, err := rt.reg.ResolveModel(targetAg)
		if err != nil {
			return true, "", err
		}
		if err := rt.store.AppendAgentSwitch(sess, targetAg.Name, targetModel.Name); err != nil {
			return true, "", err
		}
		return true, fmt.Sprintf("Switched agent to `%s` (model=`%s`).", targetAg.Name, targetModel.Name), nil

	case "/status":
		sess, _, err := rt.store.ResolveOrCreateThread(uctx, cfg.Name, threadKey, ag.Name, model.Name)
		if err != nil {
			return true, "", err
		}
		return true, fmt.Sprintf(
			"Channel: `%s` (%s)\nUser: `%s`\nSession: `%s` (%d msgs)\nAgent: `%s` · Model: `%s`\nUsage: in=%d out=%d",
			cfg.Name, cfg.Type, uctx.User, sess.Meta.ID, len(sess.Messages),
			sess.Meta.Agent, sess.Meta.Model, sess.Usage.InputTokens, sess.Usage.OutputTokens,
		), nil

	case "/help":
		return true, strings.Join([]string{
			"Available commands:",
			"- `/new` (or `/reset`) — Start a fresh conversation session",
			"- `/stop` — Cancel the currently running response",
			"- `/agent [name]` — Show or switch active agent",
			"- `/status` — Show current session, agent, and token usage",
			"- `/help` — Show this help message",
		}, "\n"), nil

	default:
		return false, "", nil
	}
}

func (rt *Runtime) resolveUserKey(cfg *config.ChannelConfig, msg InboundMessage) string {
	if strings.TrimSpace(msg.UserOverride) != "" {
		return session.SanitizeUserKey(msg.UserOverride)
	}
	if msg.IsGroup {
		chatID := msg.ChatID
		if chatID == "" {
			chatID = msg.ThreadKey
		}
		return session.SanitizeUserKey(cfg.Name, "chat", chatID)
	}
	sender := msg.SenderID
	if sender == "" {
		sender = msg.ChatID
	}
	return session.SanitizeUserKey(cfg.Name, sender)
}

func (rt *Runtime) resolveThreadKey(cfg *config.ChannelConfig, msg InboundMessage) string {
	if cfg.EffectiveSessionScope() == config.ChannelSessionScopeChat && msg.ChatID != "" {
		return msg.ChatID
	}
	if msg.ThreadKey != "" {
		return msg.ThreadKey
	}
	if msg.ChatID != "" {
		return msg.ChatID
	}
	if msg.SenderID != "" {
		return msg.SenderID
	}
	return "default"
}

func (rt *Runtime) getResponder(ctx context.Context, drv Driver, msg InboundMessage) (TurnResponder, error) {
	if msg.ExplicitResponder != nil {
		return msg.ExplicitResponder, nil
	}
	return drv.NewResponder(ctx, msg)
}

func (rt *Runtime) lockForThread(key string) *sync.Mutex {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	m, ok := rt.threadLocks[key]
	if !ok {
		m = &sync.Mutex{}
		rt.threadLocks[key] = m
	}
	return m
}

func (rt *Runtime) registerRun(lockKey string, ar *activeRun) {
	rt.mu.Lock()
	rt.activeByKey[lockKey] = ar
	rt.activeByID[ar.id] = ar
	rt.mu.Unlock()
}

func (rt *Runtime) unregisterRun(lockKey, runID string) {
	rt.mu.Lock()
	if cur, ok := rt.activeByKey[lockKey]; ok && cur.id == runID {
		delete(rt.activeByKey, lockKey)
	}
	delete(rt.activeByID, runID)
	rt.mu.Unlock()
}

func (rt *Runtime) cancelActiveByKey(lockKey string) bool {
	rt.mu.Lock()
	ar, ok := rt.activeByKey[lockKey]
	rt.mu.Unlock()
	if !ok || ar == nil {
		return false
	}
	ar.cancel()
	return true
}

func (rt *Runtime) markSeen(channelName, messageID string) bool {
	key := channelName + "\x00" + messageID
	now := time.Now()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if ts, ok := rt.dedup[key]; ok && now.Sub(ts) < 15*time.Minute {
		return false
	}
	if len(rt.dedup) > 4096 {
		cutoff := now.Add(-15 * time.Minute)
		for k, ts := range rt.dedup {
			if ts.Before(cutoff) {
				delete(rt.dedup, k)
			}
		}
	}
	rt.dedup[key] = now
	return true
}

func (rt *Runtime) logf(format string, args ...any) {
	if rt.logOut == nil {
		return
	}
	fmt.Fprintf(rt.logOut, format+"\n", args...)
}

func generateRunID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "run_" + hex.EncodeToString(b[:])
}

func mergeContexts(a, b context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(a)
	stop := context.AfterFunc(b, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}
