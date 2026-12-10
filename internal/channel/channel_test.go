package channel

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/tools"
)

type mockResponder struct {
	agent.NopObserver
	mu        sync.Mutex
	finalText string
	finalErr  error
	finished  bool
	approver  tools.Approver
}

func (m *mockResponder) Finish(_ context.Context, text string, err error) error {
	m.mu.Lock()
	m.finalText = text
	m.finalErr = err
	m.finished = true
	m.mu.Unlock()
	return nil
}

func (m *mockResponder) Approver(sessionKey, requesterID string, isGroup bool) tools.Approver {
	return m.approver
}

type mockDriver struct {
	cfg      *config.ChannelConfig
	caps     Capabilities
	toolsFn  func(InboundMessage, TurnResponder) []tools.Tool
	broker   *ApprovalBroker
	mu       sync.Mutex
	resps    []*mockResponder
	resets   int
}

func (d *mockDriver) Name() string                      { return d.cfg.Name }
func (d *mockDriver) Config() *config.ChannelConfig     { return d.cfg }
func (d *mockDriver) Capabilities() Capabilities        { return d.caps }
func (d *mockDriver) RegisterHTTP(*http.ServeMux)       {}
func (d *mockDriver) Close() error                      { return nil }
func (d *mockDriver) Start(ctx context.Context, _ func(context.Context, InboundMessage)) error {
	<-ctx.Done()
	return nil
}
func (d *mockDriver) NewResponder(_ context.Context, _ InboundMessage) (TurnResponder, error) {
	r := &mockResponder{}
	d.mu.Lock()
	d.resps = append(d.resps, r)
	d.mu.Unlock()
	return r, nil
}
func (d *mockDriver) ToolsForTurn(in InboundMessage, resp TurnResponder) []tools.Tool {
	if d.toolsFn != nil {
		return d.toolsFn(in, resp)
	}
	return nil
}
func (d *mockDriver) OnSessionReset(sessionKey string) {
	d.mu.Lock()
	d.resets++
	d.mu.Unlock()
	if d.broker != nil {
		d.broker.ClearSession(sessionKey)
	}
}

func (d *mockDriver) lastResponder() *mockResponder {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.resps) == 0 {
		return nil
	}
	return d.resps[len(d.resps)-1]
}

type fakeLLM struct {
	fn func(ctx context.Context, req *llm.GenerateRequest) (*llm.Response, error)
}

func (f *fakeLLM) Stream(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	resp, err := f.fn(ctx, req)
	if err != nil {
		return nil, err
	}
	if emit != nil {
		if txt := resp.Message.TextContent(); txt != "" {
			_ = emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: txt})
		}
	}
	return resp, nil
}

type stubFileSender struct {
	mu    sync.Mutex
	sent  map[string][]byte
}

func (s *stubFileSender) SendFile(_ context.Context, filename string, data []byte, _ string) (string, error) {
	s.mu.Lock()
	if s.sent == nil {
		s.sent = make(map[string][]byte)
	}
	s.sent[filename] = append([]byte(nil), data...)
	s.mu.Unlock()
	return "delivered:" + filename, nil
}

type stubHistoryReader struct{}

func (stubHistoryReader) ReadHistory(_ context.Context, _ int) ([]HistoryMessage, error) {
	return []HistoryMessage{{MessageID: "m0", Sender: "bob", Text: "earlier context"}}, nil
}

type stubReactor struct {
	mu     sync.Mutex
	emojis []string
}

func (r *stubReactor) React(_ context.Context, _ string, emoji string) error {
	r.mu.Lock()
	r.emojis = append(r.emojis, emoji)
	r.mu.Unlock()
	return nil
}

func TestAsymmetricCapabilitiesAndGroupIsolation(t *testing.T) {
	root := t.TempDir()
	reg := &config.Registry{
		RootDir: root,
		Models: map[string]*config.ModelConfig{
			"m1": {Name: "m1", Provider: config.ProviderOpenAI, Tools: true, Default: true},
		},
		Agents: map[string]*config.AgentConfig{
			"dm":    {Name: "dm", Model: "m1", MaxTurns: 5},
			"group": {Name: "group", Model: "m1", MaxTurns: 5},
		},
		Skills:     map[string]*config.SkillConfig{},
		MCPServers: map[string]*config.MCPServerConfig{},
		Channels:   map[string]*config.ChannelConfig{},
	}

	richSender := &stubFileSender{}
	thinSender := &stubFileSender{}
	reactor := &stubReactor{}

	richDrv := &mockDriver{
		cfg: &config.ChannelConfig{
			Name:         "feishu",
			Type:         config.ChannelTypeFeishu,
			Enabled:      true,
			DMAgent:      "dm",
			GroupAgent:   "group",
			GroupPolicy:  config.GroupPolicyMention,
			Instructions: "Use rich cards when helpful.",
		},
		caps: Capabilities{Streaming: true, RichCards: true, FileUpload: true, HistoryRead: true, Reactions: true, MarkdownDialect: "Feishu Card 2.0 Markdown"},
		toolsFn: func(in InboundMessage, _ TurnResponder) []tools.Tool {
			return BuildCommonTools(CommonToolHandlers{
				FileSender:       richSender,
				HistoryReader:    stubHistoryReader{},
				Reactor:          reactor,
				DefaultMessageID: in.MessageID,
			})
		},
	}

	thinDrv := &mockDriver{
		cfg: &config.ChannelConfig{
			Name:         "wecom",
			Type:         config.ChannelTypeWeCom,
			Enabled:      true,
			Agent:        "dm",
			Instructions: "Keep text brief.",
		},
		caps: Capabilities{FileUpload: true, MarkdownDialect: "WeCom basic markdown", MaxMessageBytes: 2000},
		toolsFn: func(in InboundMessage, _ TurnResponder) []tools.Tool {
			return BuildCommonTools(CommonToolHandlers{FileSender: thinSender})
		},
	}

	var mu sync.Mutex
	captured := map[string]struct {
		prompt string
		tools  []string
		user   string
	}{}

	rt, err := NewRuntime(RuntimeOptions{
		Registry:      reg,
		Drivers:       []Driver{richDrv, thinDrv},
		IsolationMode: sandbox.ModeOff,
		ProviderFactory: func(*config.ModelConfig) (llm.Provider, error) {
			return &fakeLLM{fn: func(_ context.Context, req *llm.GenerateRequest) (*llm.Response, error) {
				var names []string
				for _, td := range req.Tools {
					names = append(names, td.Name)
				}
				key := req.Messages[len(req.Messages)-1].TextContent()
				mu.Lock()
				captured[key] = struct {
					prompt string
					tools  []string
					user   string
				}{prompt: req.SystemPrompt, tools: names}
				mu.Unlock()
				return &llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("ok:" + key)}},
					StopReason: "stop",
				}, nil
			}}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}

	// 1. Rich channel DM gets send_file + read_history + react.
	rt.HandleMessage(context.Background(), InboundMessage{
		ChannelName: "feishu",
		ChannelType: config.ChannelTypeFeishu,
		MessageID:   "m1",
		ChatID:      "c1",
		SenderID:    "ou_alice",
		Text:        "rich-dm",
	})
	// Duplicate MessageID must be ignored.
	rt.HandleMessage(context.Background(), InboundMessage{
		ChannelName: "feishu",
		ChannelType: config.ChannelTypeFeishu,
		MessageID:   "m1",
		ChatID:      "c1",
		SenderID:    "ou_alice",
		Text:        "rich-dm-dup",
	})
	// 2. Thin channel DM gets ONLY send_file (no read_history, no react).
	rt.HandleMessage(context.Background(), InboundMessage{
		ChannelName: "wecom",
		ChannelType: config.ChannelTypeWeCom,
		MessageID:   "w1",
		ChatID:      "wc1",
		SenderID:    "emp_alice",
		Text:        "thin-dm",
	})
	// 3. Group message without mention ignored under group_policy: mention.
	rt.HandleMessage(context.Background(), InboundMessage{
		ChannelName:  "feishu",
		ChannelType:  config.ChannelTypeFeishu,
		MessageID:    "g1",
		ChatID:       "oc_team",
		SenderID:     "ou_bob",
		IsGroup:      true,
		MentionedBot: false,
		Text:         "ignored-group",
	})
	// 4. Group message WITH mention routes to group agent & group sandbox user.
	rt.HandleMessage(context.Background(), InboundMessage{
		ChannelName:  "feishu",
		ChannelType:  config.ChannelTypeFeishu,
		MessageID:    "g2",
		ChatID:       "oc_team",
		SenderID:     "ou_bob",
		SenderName:   "Bob",
		IsGroup:      true,
		MentionedBot: true,
		Text:         "group-hello",
	})

	mu.Lock()
	defer mu.Unlock()
	if _, dupRan := captured["rich-dm-dup"]; dupRan {
		t.Fatalf("duplicate message ID should have been deduplicated")
	}
	if _, grpIgnored := captured["ignored-group"]; grpIgnored {
		t.Fatalf("group message without bot mention should have been ignored")
	}

	richRec := captured["rich-dm"]
	for _, want := range []string{"channel__send_file", "channel__read_history", "channel__react"} {
		if !slices.Contains(richRec.tools, want) {
			t.Fatalf("rich channel missing tool %q (got %v)", want, richRec.tools)
		}
	}
	if !strings.Contains(richRec.prompt, "Use rich cards when helpful.") || !strings.Contains(richRec.prompt, "Active Agent: dm") {
		t.Fatalf("unexpected rich prompt:\n%s", richRec.prompt)
	}

	thinRec := captured["thin-dm"]
	if !slices.Contains(thinRec.tools, "channel__send_file") {
		t.Fatalf("thin channel should have channel__send_file")
	}
	for _, forbidden := range []string{"channel__read_history", "channel__react"} {
		if slices.Contains(thinRec.tools, forbidden) {
			t.Fatalf("thin channel must NOT expose %q (got %v)", forbidden, thinRec.tools)
		}
	}
	if !strings.Contains(thinRec.prompt, "Message Limit: ~2000 bytes") {
		t.Fatalf("thin channel prompt missing size limit:\n%s", thinRec.prompt)
	}

	// Verify group routed to group agent and isolated workspace directory data/users/feishu_chat_oc_team.
	var groupPrompt string
	for k, v := range captured {
		if strings.Contains(k, "group-hello") {
			groupPrompt = v.prompt
		}
	}
	if !strings.Contains(groupPrompt, "Active Agent: group") || !strings.Contains(groupPrompt, "User: feishu_chat_oc_team") {
		t.Fatalf("group message did not isolate to group user/agent:\n%s", groupPrompt)
	}
}

func TestSlashCommandsStopAndInboundStaging(t *testing.T) {
	root := t.TempDir()
	reg := &config.Registry{
		RootDir: root,
		Models: map[string]*config.ModelConfig{
			"m1": {Name: "m1", Provider: config.ProviderOpenAI, Tools: true, Default: true},
		},
		Agents: map[string]*config.AgentConfig{
			"default": {Name: "default", Model: "m1", MaxTurns: 5, Default: true},
			"alt":     {Name: "alt", Model: "m1", MaxTurns: 5},
		},
		Skills:     map[string]*config.SkillConfig{},
		MCPServers: map[string]*config.MCPServerConfig{},
		Channels:   map[string]*config.ChannelConfig{},
	}

	broker := NewApprovalBroker()
	drv := &mockDriver{
		cfg: &config.ChannelConfig{Name: "feishu", Type: config.ChannelTypeFeishu, Enabled: true},
		broker: broker,
	}

	started := make(chan struct{})
	rt, err := NewRuntime(RuntimeOptions{
		Registry:      reg,
		Drivers:       []Driver{drv},
		IsolationMode: sandbox.ModeOff,
		ProviderFactory: func(*config.ModelConfig) (llm.Provider, error) {
			return &fakeLLM{fn: func(ctx context.Context, req *llm.GenerateRequest) (*llm.Response, error) {
				txt := req.Messages[len(req.Messages)-1].TextContent()
				if strings.Contains(txt, "slow-task") {
					close(started)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return &llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("ack:" + txt)}},
					StopReason: "stop",
				}, nil
			}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// /agent alt switches active agent for this thread.
	rt.HandleMessage(context.Background(), InboundMessage{
		ChannelName: "feishu", ChatID: "c1", SenderID: "u1", MessageID: "cmd1", Text: "/agent alt",
	})
	if got := drv.lastResponder().finalText; !strings.Contains(got, "Switched agent to `alt`") {
		t.Fatalf("/agent response = %q", got)
	}

	// /new resets thread and notifies driver's SessionResetListener.
	rt.HandleMessage(context.Background(), InboundMessage{
		ChannelName: "feishu", ChatID: "c1", SenderID: "u1", MessageID: "cmd2", Text: "/new",
	})
	if drv.resets != 1 {
		t.Fatalf("expected OnSessionReset called once, got %d", drv.resets)
	}

	// Inbound attachment is staged cleanly under workspace/inbox/.
	rt.HandleMessage(context.Background(), InboundMessage{
		ChannelName: "feishu", ChatID: "c1", SenderID: "u1", MessageID: "att1",
		Text: "summarize this",
		Attachments: []InboundAttachment{
			{Kind: "file", Filename: "../../secret.csv", Data: []byte("a,b\n1,2\n")},
		},
	})
	staged := filepath.Join(root, "data", "users", "feishu_u1", "workspace", "inbox", "secret.csv")
	if b, err := os.ReadFile(staged); err != nil || string(b) != "a,b\n1,2\n" {
		t.Fatalf("expected staged attachment at %s, got (%q, %v)", staged, string(b), err)
	}

	// /stop cancels an in-flight slow turn immediately without waiting on the thread lock.
	var wg sync.WaitGroup
	wg.Add(1)
	slowResp := &mockResponder{}
	go func() {
		defer wg.Done()
		rt.HandleMessage(context.Background(), InboundMessage{
			ChannelName: "feishu", ChatID: "c1", SenderID: "u1", MessageID: "slow1",
			Text: "slow-task", ExplicitResponder: slowResp,
		})
	}()
	<-started
	stopResp := &mockResponder{}
	rt.HandleMessage(context.Background(), InboundMessage{
		ChannelName: "feishu", ChatID: "c1", SenderID: "u1", MessageID: "stop1",
		Text: "/stop", ExplicitResponder: stopResp,
	})
	wg.Wait()
	if !strings.Contains(stopResp.finalText, "Stopped") {
		t.Fatalf("/stop reply = %q", stopResp.finalText)
	}
	if slowResp.finalErr == nil {
		t.Fatalf("expected slow turn to end with cancellation error")
	}
}

func TestApprovalBrokerAndSandboxedSendFile(t *testing.T) {
	broker := NewApprovalBroker()
	cfg := &config.ChannelConfig{
		Name:          "feishu",
		ApprovalUsers: []string{"admin"},
	}

	// 1. Unauthorized group operator rejected, authorized operator allowed with session stickiness.
	pendingCh := make(chan *PendingApproval, 1)
	approver := &BrokerApprover{
		Broker:      broker,
		SessionKey:  "sess1",
		RequesterID: "alice",
		IsGroup:     true,
		Timeout:     2 * time.Second,
		SendPrompt: func(_ context.Context, p *PendingApproval) error {
			pendingCh <- p
			return nil
		},
	}

	resCh := make(chan bool, 1)
	go func() {
		ok, _ := approver.Approve(context.Background(), tools.ApprovalRequest{ToolName: "bash", Summary: "bash ls"})
		resCh <- ok
	}()

	p := <-pendingCh
	if _, err := broker.Resolve(p.ID, DecisionOnce, "random_user", cfg, true); err == nil {
		t.Fatalf("expected unauthorized operator to be rejected")
	}
	if _, err := broker.Resolve(p.ID, DecisionSession, "admin", cfg, true); err != nil {
		t.Fatalf("authorized resolve failed: %v", err)
	}
	if !<-resCh {
		t.Fatalf("expected approval true")
	}
	// Second call for same tool in same session returns true immediately without prompting!
	ok, err := approver.Approve(context.Background(), tools.ApprovalRequest{ToolName: "bash", Summary: "bash pwd"})
	if err != nil || !ok {
		t.Fatalf("expected sticky session approval, got (%v, %v)", ok, err)
	}

	// 2. channel__send_file must strictly stay inside user workspace (rejecting ../ escape).
	ws := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	_ = os.WriteFile(outside, []byte("secret"), 0o600)
	sb, err := sandbox.OpenFS(ws, nil, sandbox.Credential{})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	_ = sb.WriteFileAtomic("out.txt", []byte("deliverable"), 0o644)

	sender := &stubFileSender{}
	toolList := BuildCommonTools(CommonToolHandlers{FileSender: sender})
	ectx := &tools.ExecContext{WorkDir: ws, Sandbox: sb}

	argsBad, _ := json.Marshal(map[string]string{"path": outside})
	if res, _ := toolList[0].Execute(context.Background(), ectx, argsBad); !res.IsError {
		t.Fatalf("expected send_file outside workspace to fail, got %+v", res)
	}
	argsGood, _ := json.Marshal(map[string]string{"path": "out.txt"})
	if res, _ := toolList[0].Execute(context.Background(), ectx, argsGood); res.IsError {
		t.Fatalf("expected send_file inside workspace to succeed, got %+v", res)
	}
	if string(sender.sent["out.txt"]) != "deliverable" {
		t.Fatalf("unexpected sent file payload: %q", string(sender.sent["out.txt"]))
	}
}
