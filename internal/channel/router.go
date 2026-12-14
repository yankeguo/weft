package channel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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
	id            string
	user          string
	threadKey     string
	cancel        context.CancelFunc
	startedAt     time.Time
	stoppedByUser atomic.Bool
}

type refMutex struct {
	mu   sync.Mutex
	refs int
}

// Runtime coordinates multiple built-in channel Drivers, shared HTTP routing,
// per-user/group isolation, channel state persistence (./data/channels/<name>/),
// built-in slash commands, and MCP pooling.
type Runtime struct {
	reg           *config.Registry
	drivers       map[string]Driver
	states        map[string]*StateStore // channel name -> ./data/channels/<name>/
	driverOrder   []string
	store         *session.Store
	mcpMgr        *mcp.Manager
	runner        *agent.Runner
	isolationMode sandbox.Mode
	listenAddr    string
	logOut        io.Writer
	logMu         sync.Mutex

	mu          sync.Mutex
	closing     bool
	threadLocks map[string]*refMutex  // user\x00channel\x00threadKey -> ref-counted lock
	activeByKey map[string]*activeRun // user\x00channel\x00threadKey -> current running turn
	activeByID  map[string]*activeRun // runID -> current running turn
	httpSrv     *http.Server
	httpAddr    string
	wg          sync.WaitGroup
}

// NewRuntime initializes a channel Runtime ready to Start and opens per-channel
// persistent StateStores under <rootDir>/data/channels/<channel-name>/.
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
		states:        make(map[string]*StateStore, len(opts.Drivers)),
		store:         store,
		mcpMgr:        mcpMgr,
		runner:        runner,
		isolationMode: opts.IsolationMode,
		listenAddr:    strings.TrimSpace(opts.ListenAddr),
		logOut:        opts.Log,
		threadLocks:   make(map[string]*refMutex),
		activeByKey:   make(map[string]*activeRun),
		activeByID:    make(map[string]*activeRun),
	}
	for _, d := range opts.Drivers {
		if d == nil {
			continue
		}
		name := d.Name()
		if _, dup := rt.drivers[name]; dup {
			return nil, fmt.Errorf("duplicate channel driver %q", name)
		}
		st, err := OpenStateStore(opts.Registry.RootDir, name)
		if err != nil {
			return nil, fmt.Errorf("open channel state store for %q: %w", name, err)
		}
		st.SetLogger(rt.logf)
		for _, w := range st.LoadWarnings() {
			rt.logf("%s", w)
		}
		if sa, ok := d.(StateStoreAware); ok {
			sa.AttachStateStore(st)
		}
		if la, ok := d.(LoggerAware); ok {
			la.SetLogger(rt.logf)
		}
		rt.drivers[name] = d
		rt.states[name] = st
		rt.driverOrder = append(rt.driverOrder, name)
	}
	return rt, nil
}

// StateStoreFor returns the persistent StateStore for channelName under ./data/channels/<name>/.
func (rt *Runtime) StateStoreFor(channelName string) *StateStore {
	return rt.states[channelName]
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
		if cfg != nil && (cfg.Type == config.ChannelTypeHTTP || (cfg.Type == config.ChannelTypeFeishu && cfg.EffectiveMode() == config.ChannelModeWebhook)) {
			needsHTTP = true
		}
		d.RegisterHTTP(mux)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	rt.mu.Lock()
	rt.closing = false
	rt.mu.Unlock()

	errCh := make(chan error, len(rt.driverOrder)+1)
	var bgWg sync.WaitGroup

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
			IdleTimeout:       120 * time.Second,
			BaseContext:       func(net.Listener) context.Context { return runCtx },
		}
		rt.mu.Lock()
		rt.httpSrv = srv
		rt.httpAddr = ln.Addr().String()
		rt.mu.Unlock()
		rt.logf("[serve] HTTP server listening on %s (healthz=/healthz)", ln.Addr().String())
		bgWg.Add(1)
		go func() {
			defer bgWg.Done()
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("http server: %w", err)
			}
		}()
	}

	for _, name := range rt.driverOrder {
		drv := rt.drivers[name]
		rt.logChannelStartup(drv)
		bgWg.Add(1)
		go func(d Driver) {
			defer bgWg.Done()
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

	// Graceful shutdown:
	// 1. Mark runtime closing so late callbacks cannot enter WaitGroup.Add concurrently with Wait.
	// 2. Cancel runCtx so active turns unwind and finalize cleanly with bounded cleanup contexts.
	// 3. Shut down HTTP listener and drain all active turns BEFORE closing drivers and MCP pools.
	rt.logf("[serve] shutting down, draining active turns...")
	rt.mu.Lock()
	rt.closing = true
	srv := rt.httpSrv
	rt.mu.Unlock()
	cancel()

	if srv != nil {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = srv.Shutdown(shutCtx)
		shutCancel()
	}
	rt.wg.Wait()
	for _, name := range rt.driverOrder {
		_ = rt.drivers[name].Close()
	}
	bgWg.Wait()
	_ = rt.mcpMgr.Close()
	rt.logf("[serve] shutdown complete")
	return firstErr
}

func (rt *Runtime) logChannelStartup(drv Driver) {
	cfg := drv.Config()
	if cfg == nil {
		rt.logf("[channel:%s] starting", drv.Name())
		return
	}
	agentSummary := cfg.EffectiveAgent()
	modelSummary := ""
	if ag, err := rt.reg.ResolveAgent(agentSummary); err == nil && ag != nil {
		agentSummary = ag.Name
		if m, merr := rt.reg.ResolveModel(ag); merr == nil && m != nil {
			modelSummary = m.Name
		}
	}
	if agentSummary == "" {
		agentSummary = "default"
	}
	if modelSummary != "" {
		agentSummary += "/" + modelSummary
	}
	rt.logf("[channel:%s] starting type=%s agent=%s approval=dm:%s,group:%s target=%s",
		drv.Name(), cfg.Type, agentSummary,
		cfg.EffectiveApproval(false), cfg.EffectiveApproval(true),
		cfg.TargetSummary(),
	)
}

func (rt *Runtime) beginTurn() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closing {
		return false
	}
	rt.wg.Add(1)
	return true
}

func (rt *Runtime) endTurn() {
	rt.wg.Done()
}

// DispatchAsync spawns a tracked goroutine to process an inbound message.
// Calls arriving after shutdown begins are safely dropped without racing WaitGroup.Wait.
func (rt *Runtime) DispatchAsync(parentCtx, msgCtx context.Context, msg InboundMessage) {
	if !rt.beginTurn() {
		return
	}
	go func() {
		defer rt.endTurn()
		useCtx := parentCtx
		if msgCtx != nil {
			if msgCtx.Err() != nil {
				return
			}
			// Tie to parent shutdown while honoring request-scoped cancellation when provided.
			var cancel context.CancelFunc
			useCtx, cancel = mergeContexts(parentCtx, msgCtx)
			defer cancel()
		}
		rt.handleMessageTracked(useCtx, msg)
	}()
}

// HandleMessage executes the full inbound pipeline synchronously for one message.
// Exposed publicly for HTTP synchronous/SSE turns and unit tests.
func (rt *Runtime) HandleMessage(ctx context.Context, msg InboundMessage) {
	if !rt.beginTurn() {
		if msg.ExplicitResponder != nil {
			fCtx, fCancel := finishContext(ctx)
			_ = msg.ExplicitResponder.Finish(fCtx, "", errors.New("server is shutting down"))
			fCancel()
		}
		return
	}
	defer rt.endTurn()
	rt.handleMessageTracked(ctx, msg)
}

func (rt *Runtime) handleMessageTracked(ctx context.Context, msg InboundMessage) {
	drv, ok := rt.drivers[msg.ChannelName]
	if !ok {
		rt.logf("[channel:%s] unknown channel driver", msg.ChannelName)
		return
	}
	cfg := drv.Config()
	chState := rt.states[cfg.Name]

	// 1. Access control & group policy BEFORE persistent deduplication so unauthorized
	// or unmentioned group chatter never thrashes dedup.json or evicts legitimate IDs.
	rejectAccess := func(reason string) {
		if msg.ExplicitResponder != nil {
			fCtx, fCancel := finishContext(ctx)
			_ = msg.ExplicitResponder.Finish(fCtx, "", fmt.Errorf("%w: %s", ErrAccessDenied, reason))
			fCancel()
		}
	}
	if !cfg.AllowsUser(msg.SenderID) {
		rejectAccess("user not permitted")
		return
	}
	if msg.IsGroup {
		if !cfg.AllowsChat(msg.ChatID) {
			rejectAccess("chat not permitted")
			return
		}
		switch cfg.EffectiveGroupPolicy() {
		case config.GroupPolicyDisabled:
			rejectAccess("group chats disabled")
			return
		case config.GroupPolicyMention:
			if !msg.MentionedBot {
				rejectAccess("bot mention required")
				return
			}
		}
	}

	// 2. Persistent deduplication for callback retries (stored in ./data/channels/<name>/dedup.json).
	if msg.MessageID != "" && chState != nil && !chState.MarkSeen(msg.MessageID, defaultDedupTTL) {
		return
	}

	// 3. Resolve user principal and thread key.
	userKey := rt.resolveUserKey(cfg, msg)
	threadKey := rt.resolveThreadKey(cfg, msg)
	lockKey := userKey + "\x00" + cfg.Name + "\x00" + threadKey

	trimmed := strings.TrimSpace(msg.Text)
	slashCmd, slashRest := "", ""
	if strings.HasPrefix(trimmed, "/") {
		slashCmd, slashRest = splitSlashCommand(trimmed)
	}

	// 4. Handle /stop or /cancel immediately WITHOUT waiting on the per-thread lock.
	if slashCmd == "/stop" || slashCmd == "/cancel" {
		stopped := rt.cancelActiveByKey(lockKey, true)
		resp, err := rt.getResponder(ctx, drv, msg)
		if err == nil && resp != nil {
			fCtx, fCancel := finishContext(ctx)
			if stopped {
				_ = resp.Finish(fCtx, "Stopped the current run.", nil)
			} else {
				_ = resp.Finish(fCtx, "No active run to stop.", nil)
			}
			fCancel()
		}
		return
	}

	// 5. Serialize turns per (user, channel, threadKey) using ref-counted locks.
	unlockThread := rt.acquireThreadLock(lockKey)
	defer unlockThread()

	if ctx.Err() != nil {
		if msg.ExplicitResponder != nil {
			fCtx, fCancel := finishContext(ctx)
			_ = msg.ExplicitResponder.Finish(fCtx, "", ctx.Err())
			fCancel()
		}
		return
	}

	resp, err := rt.getResponder(ctx, drv, msg)
	if err != nil {
		rt.logf("[channel:%s] create responder: %v", cfg.Name, err)
		return
	}
	finishResp := func(text string, ferr error) {
		fCtx, fCancel := finishContext(ctx)
		defer fCancel()
		if err := resp.Finish(fCtx, text, ferr); err != nil {
			rt.logf("[channel:%s] responder finish error: %v", cfg.Name, err)
		}
	}

	uctx, err := session.ResolveUserContext(rt.reg.RootDir, userKey)
	if err != nil {
		finishResp("", fmt.Errorf("resolve user context: %w", err))
		return
	}
	iso, err := sandbox.PrepareUser(rt.reg.RootDir, uctx, rt.isolationMode)
	if err != nil {
		finishResp("", fmt.Errorf("prepare user isolation: %w", err))
		return
	}

	// Strictly bind this channel to its single configured agent (1 channel = 1 agent).
	ag, err := rt.reg.ResolveAgent(cfg.EffectiveAgent())
	if err != nil {
		finishResp("", err)
		return
	}
	model, err := rt.reg.ResolveModel(ag)
	if err != nil {
		finishResp("", err)
		return
	}

	// 6. Handle built-in slash commands before invoking the LLM — regardless of
	// attachments or whitespace separators so /set secrets never leak to LLM/session.jsonl.
	if slashCmd != "" {
		if handled, reply, cmdErr := rt.handleSlashCommand(drv, chState, uctx, cfg, msg, threadKey, lockKey, slashCmd, slashRest, ag, model); handled {
			finishResp(reply, cmdErr)
			return
		}
	}

	// 7. Resolve or create thread-bound session persisted in ./data/channels/<name>/threads.json.
	sess, err := rt.resolveOrCreateChannelSession(chState, uctx, cfg, msg.ChatID, msg.IsGroup, threadKey, ag.Name, model.Name)
	if err != nil {
		finishResp("", fmt.Errorf("resolve session: %w", err))
		return
	}
	// If the channel's configured agent changed across restarts, enforce the channel's bound agent.
	if sess.Meta.Agent != ag.Name || sess.Meta.Model != model.Name {
		if err := rt.store.AppendAgentSwitch(sess, ag.Name, model.Name); err != nil {
			rt.logf("[channel:%s] append agent switch: %v", cfg.Name, err)
		}
	}

	// 8. Stage inbound attachments safely via sandbox.FS (enforcing MaxAssetBytes and
	// normalizing image MIME types so both vision inspection and workspace tools work).
	var (
		stagedFiles []string
		attachNotes []string
		imageParts  []llm.ContentPart
	)
	if len(msg.Attachments) > 0 {
		sbFS, err := sandbox.OpenFS(uctx.WorkspaceDir, nil, iso.Cred)
		if err != nil {
			finishResp("", fmt.Errorf("open workspace sandbox: %w", err))
			return
		}
		for _, att := range msg.Attachments {
			if len(att.Data) == 0 {
				continue
			}
			if len(att.Data) > session.MaxAssetBytes {
				attachNotes = append(attachNotes, fmt.Sprintf("Skipped attachment %q: exceeds max size (%s)", att.Filename, llm.FormatByteSize(session.MaxAssetBytes)))
				continue
			}
			rel, werr := sbFS.WriteInboundFile("inbox", att.Filename, att.Data)
			if werr != nil {
				attachNotes = append(attachNotes, fmt.Sprintf("Failed to stage attachment %q: %v", att.Filename, werr))
			} else {
				stagedFiles = append(stagedFiles, rel)
			}
			if att.Kind == "image" {
				mimeType := normalizeImageMIME(att.MIMEType, att.Data)
				if model.Vision && isVisionImageMIME(mimeType) {
					imageParts = append(imageParts, llm.ImagePart(mimeType, att.Data, att.Filename))
				} else if !model.Vision && rel != "" {
					attachNotes = append(attachNotes, fmt.Sprintf("Image %q saved to %s (active model %q has vision: false)", att.Filename, rel, model.Name))
				}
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
		finishResp("", errors.New("empty message"))
		return
	}

	// 9. Validate optional approval (downward-only) and thinking overrides before starting run.
	approvalMode := tools.ApprovalMode(cfg.EffectiveApproval(msg.IsGroup))
	if rawOverride := strings.TrimSpace(msg.ApprovalOverride); rawOverride != "" {
		want := tools.ApprovalMode(strings.ToLower(rawOverride))
		baseRank, _ := approvalModeRank(approvalMode)
		wantRank, ok := approvalModeRank(want)
		if !ok {
			finishResp("", fmt.Errorf("invalid approval override %q (expected readonly|ask|auto)", msg.ApprovalOverride))
			return
		}
		if wantRank > baseRank {
			finishResp("", fmt.Errorf("%w: cannot escalate approval mode from %q to %q", ErrAccessDenied, approvalMode, want))
			return
		}
		approvalMode = want
	}

	var thinkingOverride *config.ThinkingConfig
	if strings.TrimSpace(msg.ThinkingOverride) != "" {
		tc, perr := config.ParseThinkingEffort(msg.ThinkingOverride)
		if perr != nil {
			finishResp("", perr)
			return
		}
		thinkingOverride = &tc
	}

	// 10. Collect dynamic channel-provided tools & stable <channel_context>.
	var extraTools []tools.Tool
	var allowedChannelTools []tools.Tool
	if model.Tools {
		if tp, ok := drv.(ToolProvider); ok {
			extraTools = tp.ToolsForTurn(msg, resp)
		}
		for _, ct := range extraTools {
			if ct != nil && ag.AllowsTool(ct.Name()) {
				allowedChannelTools = append(allowedChannelTools, ct)
			}
		}
	}
	chContext := BuildChannelContext(cfg, drv.Capabilities(), msg.IsGroup, allowedChannelTools)

	// 11. Track active run and notify SessionAwareResponder BEFORE creating Approver
	// so responders like HTTP SSE already know runID when constructing BrokerApprover.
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

	var approver tools.Approver = tools.StaticApprover{Allow: false}
	if ap, ok := resp.(ApprovalCapableResponder); ok {
		if a := ap.Approver(lockKey, msg.SenderID, msg.IsGroup); a != nil {
			approver = a
		}
	}
	var userApprovalRequester tools.UserApprovalRequester
	if uap, ok := resp.(UserApprovalCapableResponder); ok {
		userApprovalRequester = uap.UserApprovalRequester(lockKey, msg.SenderID, msg.IsGroup)
	}

	res, turnErr := rt.runner.RunTurn(turnCtx, agent.TurnRequest{
		Session:               sess,
		UserContext:           uctx,
		Agent:                 ag,
		Model:                 model,
		ThinkingOverride:      thinkingOverride,
		UserParts:             userParts,
		ExtraTools:            extraTools,
		ChannelContext:        chContext,
		Observer:              resp,
		Approver:              approver,
		UserApprovalRequester: userApprovalRequester,
		ApprovalMode:          approvalMode,
		Isolation:             iso,
	})

	finalText := ""
	if res != nil {
		finalText = res.FinalMessage.TextContent()
	}
	if turnErr != nil && ar.stoppedByUser.Load() && errors.Is(turnErr, context.Canceled) {
		turnErr = fmt.Errorf("run stopped by user: %w", context.Canceled)
	}
	finishResp(finalText, turnErr)
}

func (rt *Runtime) resolveOrCreateChannelSession(
	chState *StateStore,
	uctx *session.UserContext,
	cfg *config.ChannelConfig,
	chatID string,
	isGroup bool,
	threadKey, agentName, modelName string,
) (*session.Session, error) {
	stateKey := uctx.User + "\x00" + threadKey
	if chState != nil {
		if binding, ok := chState.GetThread(stateKey); ok && binding.User == uctx.User {
			sess, err := rt.store.Load(uctx.User, binding.SessionID)
			if err == nil {
				return sess, nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				rt.logf("[channel:%s] failed to load bound session %s for user %s: %v", cfg.Name, binding.SessionID, uctx.User, err)
				return nil, fmt.Errorf("load bound session %s: %w", binding.SessionID, err)
			}
		}
	}
	sess, err := rt.store.Create(uctx, session.Meta{
		Channel:   cfg.Name,
		ThreadKey: threadKey,
		Agent:     agentName,
		Model:     modelName,
		WorkDir:   uctx.WorkDir,
	})
	if err != nil {
		return nil, err
	}
	if chState != nil {
		if err := chState.SetThread(stateKey, ThreadBinding{
			User:      uctx.User,
			SessionID: sess.Meta.ID,
			ChatID:    chatID,
			IsGroup:   isGroup,
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			return nil, err
		}
	}
	return sess, nil
}

// ResetChannelThread starts a fresh session for (channelName, userKey, threadKey),
// cancels any in-flight turn on that thread, acquires the per-thread lock,
// persists the updated binding under ./data/channels/<channelName>/threads.json,
// closes session-scoped MCP servers, and clears sticky session approvals.
func (rt *Runtime) ResetChannelThread(channelName, userKey, threadKey string) (*session.Session, *config.AgentConfig, *config.ModelConfig, error) {
	drv, ok := rt.drivers[channelName]
	if !ok {
		return nil, nil, nil, fmt.Errorf("unknown channel %q", channelName)
	}
	cfg := drv.Config()
	chState := rt.states[channelName]
	if strings.TrimSpace(userKey) != "" {
		userKey = session.SanitizeUserKey(userKey)
	}
	uctx, err := session.ResolveUserContext(rt.reg.RootDir, userKey)
	if err != nil {
		return nil, nil, nil, err
	}
	threadKey = strings.TrimSpace(threadKey)
	if threadKey == "" {
		// Align with resolveThreadKey: when threadKey & chatID are omitted, sender/user is the thread key.
		threadKey = uctx.User
	}
	ag, err := rt.reg.ResolveAgent(cfg.EffectiveAgent())
	if err != nil {
		return nil, nil, nil, err
	}
	model, err := rt.reg.ResolveModel(ag)
	if err != nil {
		return nil, nil, nil, err
	}

	lockKey := uctx.User + "\x00" + cfg.Name + "\x00" + threadKey
	rt.cancelActiveByKey(lockKey, true)
	unlockThread := rt.acquireThreadLock(lockKey)
	defer unlockThread()

	stateKey := uctx.User + "\x00" + threadKey
	var prevChatID string
	var prevIsGroup bool
	if chState != nil {
		if prev, ok := chState.GetThread(stateKey); ok && prev.User == uctx.User {
			prevChatID = prev.ChatID
			prevIsGroup = prev.IsGroup
			_ = rt.mcpMgr.CloseSession(uctx.User, prev.SessionID)
		}
	}
	if rl, ok := drv.(SessionResetListener); ok {
		rl.OnSessionReset(lockKey)
	}
	sess, err := rt.store.Create(uctx, session.Meta{
		Channel:   cfg.Name,
		ThreadKey: threadKey,
		Agent:     ag.Name,
		Model:     model.Name,
		WorkDir:   uctx.WorkDir,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	if chState != nil {
		if err := chState.SetThread(stateKey, ThreadBinding{
			User:      uctx.User,
			SessionID: sess.Meta.ID,
			ChatID:    prevChatID,
			IsGroup:   prevIsGroup,
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			return nil, nil, nil, err
		}
	}
	return sess, ag, model, nil
}

func (rt *Runtime) handleSlashCommand(
	drv Driver,
	chState *StateStore,
	uctx *session.UserContext,
	cfg *config.ChannelConfig,
	msg InboundMessage,
	threadKey, lockKey, cmd, rest string,
	ag *config.AgentConfig,
	model *config.ModelConfig,
) (handled bool, reply string, err error) {
	chatID := msg.ChatID
	isGroup := msg.IsGroup
	switch cmd {
	case "/new", "/reset", "/clear":
		stateKey := uctx.User + "\x00" + threadKey
		if chState != nil {
			if prev, ok := chState.GetThread(stateKey); ok && prev.User == uctx.User {
				_ = rt.mcpMgr.CloseSession(uctx.User, prev.SessionID)
			}
		}
		if rl, ok := drv.(SessionResetListener); ok {
			rl.OnSessionReset(lockKey)
		}
		sess, err := rt.store.Create(uctx, session.Meta{
			Channel:   cfg.Name,
			ThreadKey: threadKey,
			Agent:     ag.Name,
			Model:     model.Name,
			WorkDir:   uctx.WorkDir,
		})
		if err != nil {
			return true, "", err
		}
		if chState != nil {
			if err := chState.SetThread(stateKey, ThreadBinding{
				User:      uctx.User,
				SessionID: sess.Meta.ID,
				ChatID:    chatID,
				IsGroup:   isGroup,
				UpdatedAt: time.Now().UTC(),
			}); err != nil {
				return true, "", err
			}
		}
		return true, fmt.Sprintf("Started a new session (`%s`, agent=`%s`, model=`%s`).", sess.Meta.ID, ag.Name, model.Name), nil

	case "/set":
		key, val, err := session.ParseSetArgs(rest)
		if err != nil {
			return true, err.Error(), nil
		}
		if err := session.SetUserEnv(uctx.UserDir, key, val); err != nil {
			return true, fmt.Sprintf("Failed to save `%s`: %v", key, err), nil
		}
		_ = rt.mcpMgr.CloseUser(uctx.User)
		msg := fmt.Sprintf("Saved user environment variable `%s` (`%s`). Subsequent bash commands and MCP servers will use it automatically.", key, session.MaskEnvValue(val))
		if isGroup {
			msg += "\n\n⚠️ Note: this was set in a group chat and applies to the shared group workspace. For personal credentials, recall your message and run `/set` in a direct message."
		}
		return true, msg, nil

	case "/unset":
		key := strings.TrimSpace(rest)
		if key == "" {
			return true, "Usage: `/unset <KEY>`", nil
		}
		existed, err := session.UnsetUserEnv(uctx.UserDir, key)
		if err != nil {
			return true, fmt.Sprintf("Failed to remove `%s`: %v", key, err), nil
		}
		_ = rt.mcpMgr.CloseUser(uctx.User)
		if !existed {
			return true, fmt.Sprintf("User environment variable `%s` is not set.", key), nil
		}
		return true, fmt.Sprintf("Removed user environment variable `%s`.", key), nil

	case "/env":
		userEnv, err := session.LoadUserEnv(uctx.UserDir)
		if err != nil {
			return true, "", err
		}
		report := agent.FormatUserEnvReport(rt.reg, ag, userEnv, uctx.User)
		if isGroup {
			report += "\n\n⚠️ Note: this shows the shared group workspace environment. Do not run `/set` with personal credentials in a group chat — configure personal tokens in a direct message."
		}
		return true, report, nil

	case "/agent":
		return true, fmt.Sprintf("Channel `%s` is bound to agent `%s` (model=`%s`).", cfg.Name, ag.Name, model.Name), nil

	case "/status":
		stateKey := uctx.User + "\x00" + threadKey
		var sess *session.Session
		if chState != nil {
			if binding, ok := chState.GetThread(stateKey); ok && binding.User == uctx.User {
				if loaded, lerr := rt.store.Load(uctx.User, binding.SessionID); lerr == nil {
					sess = loaded
				}
			}
		}
		approval := cfg.EffectiveApproval(isGroup)
		if sess == nil {
			return true, fmt.Sprintf(
				"Channel: `%s` (%s)\nUser: `%s`\nSession: `(none yet)`\nAgent: `%s` · Model: `%s`\nApproval: `%s`",
				cfg.Name, cfg.Type, uctx.User, ag.Name, model.Name, approval,
			), nil
		}
		return true, fmt.Sprintf(
			"Channel: `%s` (%s)\nUser: `%s`\nSession: `%s` (%d msgs)\nAgent: `%s` · Model: `%s`\nApproval: `%s`\nUsage: in=%d out=%d",
			cfg.Name, cfg.Type, uctx.User, sess.Meta.ID, len(sess.Messages),
			ag.Name, model.Name, approval, sess.Usage.InputTokens, sess.Usage.OutputTokens,
		), nil

	case "/whoami", "/id":
		return true, formatWhoamiReply(cfg, msg, uctx), nil

	case "/help":
		return true, strings.Join([]string{
			"Available commands:",
			"- `/new` (or `/reset`, `/clear`) — Start a fresh conversation session",
			"- `/stop` (or `/cancel`) — Cancel the currently running response",
			"- `/env` — List declared and configured per-user environment variables",
			"- `/set <KEY> <VALUE>` (or `/set <KEY>=<VALUE>`) — Save a personal environment variable (for skills & MCP)",
			"- `/unset <KEY>` — Remove a saved environment variable",
			"- `/agent` — Show the bound agent and model for this channel",
			"- `/status` — Show current session, bound agent, approval policy, and token usage",
			"- `/whoami` (or `/id`) — Show your user ID, chat ID, and workspace user (for `approval_users` / `allow_users` / `allow_chats`)",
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

func (rt *Runtime) acquireThreadLock(key string) func() {
	rt.mu.Lock()
	entry, ok := rt.threadLocks[key]
	if !ok {
		entry = &refMutex{}
		rt.threadLocks[key] = entry
	}
	entry.refs++
	rt.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		rt.mu.Lock()
		entry.refs--
		if entry.refs == 0 && rt.threadLocks[key] == entry {
			delete(rt.threadLocks, key)
		}
		rt.mu.Unlock()
	}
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

func (rt *Runtime) cancelActiveByKey(lockKey string, byUser bool) bool {
	rt.mu.Lock()
	ar, ok := rt.activeByKey[lockKey]
	rt.mu.Unlock()
	if !ok || ar == nil {
		return false
	}
	if byUser {
		ar.stoppedByUser.Store(true)
	}
	ar.cancel()
	return true
}

func (rt *Runtime) logf(format string, args ...any) {
	if rt.logOut == nil {
		return
	}
	ts := time.Now().Format("2006-01-02 15:04:05")
	line := fmt.Sprintf("%s "+format+"\n", append([]any{ts}, args...)...)
	rt.logMu.Lock()
	_, _ = io.WriteString(rt.logOut, line)
	rt.logMu.Unlock()
}

func splitSlashCommand(trimmed string) (cmd, rest string) {
	idx := strings.IndexAny(trimmed, " \t\r\n")
	if idx == -1 {
		return strings.ToLower(trimmed), ""
	}
	return strings.ToLower(trimmed[:idx]), strings.TrimSpace(trimmed[idx+1:])
}

func formatWhoamiReply(cfg *config.ChannelConfig, msg InboundMessage, uctx *session.UserContext) string {
	senderID := sanitizeInlineSingleLine(msg.SenderID)
	chatID := sanitizeInlineSingleLine(msg.ChatID)
	senderName := sanitizeInlineSingleLine(msg.SenderName)

	scope := "direct message"
	if msg.IsGroup {
		scope = "group chat"
	}

	var lines []string
	if senderID != "" {
		lines = append(lines, fmt.Sprintf("User ID: %s", formatInlineCode(senderID)))
	} else {
		lines = append(lines, "User ID: `(unknown)`")
	}
	if senderName != "" {
		lines = append(lines, fmt.Sprintf("Sender Name: %s", formatInlineCode(senderName)))
	}
	lines = append(lines, fmt.Sprintf("Workspace User: %s", formatInlineCode(uctx.User)))
	lines = append(lines, fmt.Sprintf("Channel: %s (%s · %s)", formatInlineCode(cfg.Name), cfg.Type, scope))
	if chatID != "" {
		lines = append(lines, fmt.Sprintf("Chat ID: %s", formatInlineCode(chatID)))
	}

	cfgPath := formatInlineCode("./channels/" + cfg.Name + ".md")
	switch {
	case senderID != "" && msg.IsGroup && chatID != "":
		lines = append(lines, "", fmt.Sprintf(
			"Use %s for `approval_users` / `allow_users`, and %s for `allow_chats` in %s.",
			formatInlineCode(senderID), formatInlineCode(chatID), cfgPath,
		))
	case senderID != "":
		lines = append(lines, "", fmt.Sprintf(
			"Use %s for `approval_users` / `allow_users` in %s.",
			formatInlineCode(senderID), cfgPath,
		))
	case msg.IsGroup && chatID != "":
		lines = append(lines, "", fmt.Sprintf(
			"Use %s for `allow_chats` in %s.",
			formatInlineCode(chatID), cfgPath,
		))
	}
	return strings.Join(lines, "\n")
}

func sanitizeInlineSingleLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func approvalModeRank(m tools.ApprovalMode) (int, bool) {
	switch m {
	case tools.ApprovalReadOnly:
		return 0, true
	case tools.ApprovalAsk:
		return 1, true
	case tools.ApprovalAuto:
		return 2, true
	default:
		return 0, false
	}
}

func normalizeImageMIME(rawMIME string, data []byte) string {
	if trimmed := strings.TrimSpace(rawMIME); trimmed != "" {
		if mt, _, err := mime.ParseMediaType(trimmed); err == nil {
			mt = strings.ToLower(strings.TrimSpace(mt))
			if strings.HasPrefix(mt, "image/") {
				return mt
			}
		}
	}
	if len(data) == 0 {
		return ""
	}
	detected := http.DetectContentType(data[:min(len(data), 512)])
	if mt, _, err := mime.ParseMediaType(detected); err == nil {
		return strings.ToLower(strings.TrimSpace(mt))
	}
	return strings.ToLower(strings.TrimSpace(detected))
}

func isVisionImageMIME(mt string) bool {
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

func finishContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx != nil && ctx.Err() == nil {
		return ctx, func() {}
	}
	base := context.Background()
	if ctx != nil {
		base = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(base, 10*time.Second)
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
