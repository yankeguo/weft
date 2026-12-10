package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

// StatusSnapshot supplies header-bar metadata rendered at the top of the TUI.
type StatusSnapshot struct {
	Mode          string // "chat" | "setup"
	Version       string
	User          string
	Location      string
	Agent         string
	Model         string
	Provider      string
	ModelID       string
	Vision        bool
	Thinking      string
	SessionID     string
	PendingImages []string
	Usage         llm.Usage
}

// SlashCommand describes an entry in the floating slash-command completion popup.
type SlashCommand struct {
	Name        string
	ArgsHint    string
	Description string
}

// CommandResult describes the UI effect of executing a slash command.
type CommandResult struct {
	Output         string   // Markdown or plain text rendered in a system block
	IsError        bool     // Styles Output as an error notice
	IsSuccess      bool     // Styles Output as a success notice
	ClearHistory   bool     // Clears visible blocks before adding Output/Blocks
	ReplaceBlocks  []Block  // Replaces entire conversation viewport (e.g. /resume)
	Blocks         []Block  // Optional structured blocks appended (e.g. BlockDiagnostics)
	Quit           bool     // Exits the TUI cleanly
	TriggerTurn    string   // Optional: immediately dispatch an LLM turn with this prompt
	DisplayPrompt  string   // Optional: concise label shown in the User block when TriggerTurn runs
	AttachedImages []string // Display names of images attached to TriggerTurn
}

// Controller decouples chat/setup domain logic from the shared Bubble Tea TUI.
type Controller interface {
	Status() StatusSnapshot
	Commands() []SlashCommand
	CompleteArg(cmd, prefix string) []string
	InitialBlocks() []Block
	HistoryFile() string
	HandleCommand(ctx context.Context, line string) CommandResult
	RunTurn(ctx context.Context, text string, obs agent.Observer, approver tools.Approver) error
}

// BlockKind discriminates renderable entries in the conversation viewport.
type BlockKind int

const (
	BlockSystem BlockKind = iota
	BlockDiagnostics
	BlockUser
	BlockThinking
	BlockTool
	BlockSubagent
	BlockAssistant
	BlockNotice
)

// Block represents a single structured conversation element rendered in the viewport.
type Block struct {
	Kind      BlockKind
	Title     string
	Body      string
	ModelName string
	Images    []string
	ToolID    string
	ToolName  string
	Summary   string
	Result    string
	IsError   bool
	IsSuccess bool
	Done      bool
	Depth     int
	Diags     []DiagItem
	StartedAt time.Time
	Duration  time.Duration

	// Cached Glamour Markdown rendering for BlockAssistant / BlockSystem blocks.
	cachedWidth   int
	cachedBodyLen int
	cachedRender  string
}

// DiagItem represents a structured diagnostic line rendered inside a BlockDiagnostics card.
type DiagItem struct {
	Severity string // "error" | "warning"
	Location string
	Message  string
}

// Run launches the full-screen Bubble Tea TUI for the provided Controller.
func Run(ctx context.Context, ctrl Controller) error {
	// Detect initial dark/light background once before entering Bubble Tea alt-screen;
	// Bubble Tea v2 also delivers tea.BackgroundColorMsg dynamically via Init.
	isDark := lipgloss.HasDarkBackground(os.Stdin, os.Stdout)

	m := newChatModel(ctx, ctrl, isDark)
	prog := tea.NewProgram(
		m,
		tea.WithContext(ctx),
	)
	m.program = prog
	m.approver = NewChannelApprover(prog)

	_, err := prog.Run()
	return err
}

// Messages delivered from background LLM/tool goroutines to the Bubble Tea update loop.
type (
	thinkingDeltaMsg  struct{ text string }
	textDeltaMsg      struct{ text string }
	toolStartMsg      struct{ id, name, summary string }
	toolResultMsg     struct{ id, name, preview string; isError bool }
	subagentStartMsg  struct{ target, task string; depth int }
	subagentEndMsg    struct{ target string; err error }
	usageUpdateMsg    struct{ usage llm.Usage }
	turnFinishedMsg   struct{ err error }
	streamRenderTick  struct{}
)

// tuiObserver forwards agent.Observer callbacks safely to tea.Program.Send.
type tuiObserver struct {
	program *tea.Program
}

func (o *tuiObserver) OnThinkingDelta(text string) {
	if text != "" && o.program != nil {
		o.program.Send(thinkingDeltaMsg{text: text})
	}
}

func (o *tuiObserver) OnTextDelta(text string) {
	if text != "" && o.program != nil {
		o.program.Send(textDeltaMsg{text: text})
	}
}

func (o *tuiObserver) OnToolCallStart(id, name, summary string) {
	if o.program != nil {
		o.program.Send(toolStartMsg{id: id, name: name, summary: summary})
	}
}

func (o *tuiObserver) OnToolCallResult(id, name string, res tools.Result) {
	if o.program != nil {
		o.program.Send(toolResultMsg{
			id:      id,
			name:    name,
			preview: tools.SummarizeParts(res.Parts, 140),
			isError: res.IsError,
		})
	}
}

func (o *tuiObserver) OnSubagentStart(target, task string, depth int) {
	if o.program != nil {
		o.program.Send(subagentStartMsg{target: target, task: task, depth: depth})
	}
}

func (o *tuiObserver) OnSubagentEnd(target string, err error) {
	if o.program != nil {
		o.program.Send(subagentEndMsg{target: target, err: err})
	}
}

func (o *tuiObserver) OnUsage(u llm.Usage) {
	if o.program != nil {
		o.program.Send(usageUpdateMsg{usage: u})
	}
}

func (o *tuiObserver) OnTurnEnd(string) {}

type chatModel struct {
	rootCtx  context.Context
	ctrl     Controller
	theme    Theme
	md       *MarkdownRenderer
	program  *tea.Program
	approver *ChannelApprover

	width  int
	height int
	ready  bool

	viewport viewport.Model
	input    textarea.Model
	spin     spinner.Model

	blocks            []Block
	showThinking      bool
	busy              bool
	busyLabel         string
	turnStartedAt     time.Time
	turnUsage         llm.Usage
	cancelTurn        context.CancelFunc
	dirtyStream       bool
	hasUnseenOutput   bool
	lastCtrlCAt       time.Time
	activeAssistIndex int
	activeThinkIndex  int

	// Pending inline approval prompt
	pendingApproval *approvalRequestMsg

	// Floating autocomplete popup state (slash commands OR command arguments)
	popupMatches []SlashCommand
	popupArgs    []string
	popupArgCmd  string
	popupIndex   int
	popupOffset  int

	// Prompt input history
	history      []string
	historyIdx   int
	historyDraft string
}

func newChatModel(ctx context.Context, ctrl Controller, isDark bool) *chatModel {
	ta := textarea.New()
	if ctrl.Status().Mode == "setup" {
		ta.Placeholder = "Describe what to configure, or type /fix, /check..."
	} else {
		ta.Placeholder = "Ask anything, or type / for commands..."
	}
	ta.Prompt = "❯ "
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	ta.SetHeight(1)
	ta.MaxHeight = 6
	ta.Focus()
	// Use Enter to submit (we handle Enter in Update); Ctrl+J / Alt+Enter inserts newline.
	ta.KeyMap.InsertNewline.SetKeys("ctrl+j", "alt+enter")

	sp := spinner.New()
	sp.Spinner = spinner.Dot

	m := &chatModel{
		rootCtx:           ctx,
		ctrl:              ctrl,
		theme:             NewTheme(isDark),
		md:                NewMarkdownRenderer(isDark),
		input:             ta,
		spin:              sp,
		blocks:            ctrl.InitialBlocks(),
		showThinking:      false, // Collapsed by default; Ctrl+T toggles anytime!
		activeAssistIndex: -1,
		activeThinkIndex:  -1,
		historyIdx:        -1,
	}
	m.loadHistory()
	return m
}

func (m *chatModel) Init() tea.Cmd {
	// Only blink cursor & query terminal theme while idle; spinner starts when a turn begins.
	return tea.Batch(textarea.Blink, tea.RequestBackgroundColor)
}

func (m *chatModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		isDark := msg.IsDark()
		m.theme = NewTheme(isDark)
		m.md = NewMarkdownRenderer(isDark)
		for i := range m.blocks {
			m.blocks[i].cachedWidth = 0
			m.blocks[i].cachedRender = ""
		}
		m.relayout(false)
		return m, nil

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if !m.ready {
			m.viewport = viewport.New(
				viewport.WithWidth(m.width),
				viewport.WithHeight(max(4, m.height-8)),
			)
			m.viewport.MouseWheelEnabled = true
			m.viewport.MouseWheelDelta = 3
			m.ready = true
		}
		m.relayout(true)
		return m, nil

	case spinner.TickMsg:
		if !m.busy {
			return m, nil
		}
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		// Refresh spinning indicators & elapsed timers smoothly without invalidating Markdown cache.
		m.refreshViewport(false, false)
		return m, cmd

	case streamRenderTick:
		if !m.busy {
			return m, nil
		}
		if m.dirtyStream {
			m.dirtyStream = false
			m.refreshViewport(false, true)
		}
		return m, tea.Tick(80*time.Millisecond, func(time.Time) tea.Msg {
			return streamRenderTick{}
		})

	case thinkingDeltaMsg:
		m.appendThinking(msg.text)
		m.dirtyStream = true
		return m, nil

	case textDeltaMsg:
		m.appendAssistantText(msg.text)
		m.dirtyStream = true
		return m, nil

	case toolStartMsg:
		m.finalizeActiveStreamingBlocks()
		m.busyLabel = "Running " + msg.name + "..."
		m.blocks = append(m.blocks, Block{
			Kind:      BlockTool,
			ToolID:    msg.id,
			ToolName:  msg.name,
			Summary:   msg.summary,
			StartedAt: time.Now(),
			Done:      false,
		})
		m.refreshViewport(false, true)
		return m, nil

	case toolResultMsg:
		updated := false
		for i := len(m.blocks) - 1; i >= 0; i-- {
			if m.blocks[i].Kind == BlockTool && m.blocks[i].ToolID == msg.id {
				m.blocks[i].Result = msg.preview
				m.blocks[i].IsError = msg.isError
				m.blocks[i].Done = true
				if !m.blocks[i].StartedAt.IsZero() {
					m.blocks[i].Duration = time.Since(m.blocks[i].StartedAt)
				}
				updated = true
				break
			}
		}
		if !updated {
			m.blocks = append(m.blocks, Block{
				Kind:     BlockTool,
				ToolID:   msg.id,
				ToolName: msg.name,
				Summary:  msg.name,
				Result:   msg.preview,
				IsError:  msg.isError,
				Done:     true,
			})
		}
		m.busyLabel = "Thinking..."
		m.refreshViewport(false, true)
		return m, nil

	case subagentStartMsg:
		m.finalizeActiveStreamingBlocks()
		m.busyLabel = fmt.Sprintf("Subagent %s running...", msg.target)
		m.blocks = append(m.blocks, Block{
			Kind:      BlockSubagent,
			Title:     msg.target,
			Summary:   msg.task,
			Depth:     msg.depth,
			StartedAt: time.Now(),
			Done:      false,
		})
		m.refreshViewport(false, true)
		return m, nil

	case subagentEndMsg:
		for i := len(m.blocks) - 1; i >= 0; i-- {
			if m.blocks[i].Kind == BlockSubagent && m.blocks[i].Title == msg.target && !m.blocks[i].Done {
				m.blocks[i].Done = true
				if !m.blocks[i].StartedAt.IsZero() {
					m.blocks[i].Duration = time.Since(m.blocks[i].StartedAt)
				}
				if msg.err != nil {
					m.blocks[i].IsError = true
					m.blocks[i].Result = msg.err.Error()
				}
				break
			}
		}
		m.busyLabel = "Generating..."
		m.refreshViewport(false, true)
		return m, nil

	case usageUpdateMsg:
		m.turnUsage.Add(msg.usage)
		return m, nil

	case approvalRequestMsg:
		req := msg
		m.pendingApproval = &req
		m.relayout(false)
		return m, nil

	case turnFinishedMsg:
		m.finalizeActiveStreamingBlocks()
		m.busy = false
		m.busyLabel = ""
		m.turnStartedAt = time.Time{}
		m.turnUsage = llm.Usage{}
		m.cancelTurn = nil
		m.pendingApproval = nil
		m.dirtyStream = false
		if msg.err != nil {
			if errors.Is(msg.err, context.Canceled) {
				m.blocks = append(m.blocks, Block{
					Kind:    BlockNotice,
					Body:    "Turn interrupted.",
					IsError: false,
				})
			} else {
				m.blocks = append(m.blocks, Block{
					Kind:    BlockNotice,
					Body:    msg.err.Error(),
					IsError: true,
				})
			}
		}
		m.input.Focus()
		m.relayout(false)
		return m, textarea.Blink

	case tea.MouseMsg:
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		if m.viewport.AtBottom() {
			m.hasUnseenOutput = false
		}
		return m, cmd

	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}

	var cmd tea.Cmd
	if !m.busy && m.pendingApproval == nil {
		m.input, cmd = m.input.Update(msg)
	}
	return m, cmd
}

func (m *chatModel) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// 1. Inline tool approval card has top key priority (still allowing viewport scroll to inspect context).
	if m.pendingApproval != nil {
		switch strings.ToLower(msg.String()) {
		case "y", "enter":
			m.resolveApproval(decisionAllowOnce)
		case "a":
			m.resolveApproval(decisionAllowAlways)
		case "n", "esc":
			m.resolveApproval(decisionDeny)
		case "pgup", "ctrl+u":
			m.viewport.HalfPageUp()
		case "pgdown":
			m.viewport.HalfPageDown()
			if m.viewport.AtBottom() {
				m.hasUnseenOutput = false
			}
		case "ctrl+c":
			m.resolveApproval(decisionDeny)
			if m.cancelTurn != nil {
				m.cancelTurn()
			}
		}
		return m, nil
	}

	// 2. Global TUI shortcuts that work anytime (even while streaming!).
	switch msg.String() {
	case "ctrl+t":
		m.showThinking = !m.showThinking
		m.refreshViewport(false, false)
		return m, nil
	case "ctrl+l":
		m.viewport.GotoBottom()
		m.hasUnseenOutput = false
		m.relayout(true)
		return m, nil
	case "pgup", "ctrl+u":
		m.viewport.HalfPageUp()
		return m, nil
	case "pgdown":
		m.viewport.HalfPageDown()
		if m.viewport.AtBottom() {
			m.hasUnseenOutput = false
		}
		return m, nil
	case "end":
		if strings.TrimSpace(m.input.Value()) == "" {
			m.viewport.GotoBottom()
			m.hasUnseenOutput = false
			return m, nil
		}
	case "home":
		if strings.TrimSpace(m.input.Value()) == "" {
			m.viewport.GotoTop()
			return m, nil
		}
	case "ctrl+c":
		if m.busy {
			if m.cancelTurn != nil {
				m.cancelTurn()
			}
			return m, nil
		}
		if strings.TrimSpace(m.input.Value()) != "" {
			m.input.Reset()
			m.syncInputHeightAndPopup()
			return m, nil
		}
		if time.Since(m.lastCtrlCAt) < 2*time.Second {
			return m, tea.Quit
		}
		m.lastCtrlCAt = time.Now()
		m.blocks = append(m.blocks, Block{
			Kind: BlockNotice,
			Body: "Press Ctrl+C again, Ctrl+D, or type /exit to quit.",
		})
		m.refreshViewport(true, true)
		return m, nil
	case "esc":
		if m.busy {
			if m.cancelTurn != nil {
				m.cancelTurn()
			}
			return m, nil
		}
		if m.hasPopup() {
			m.clearPopup()
			m.relayout(false)
			return m, nil
		}
		return m, nil
	case "ctrl+d":
		if !m.busy && strings.TrimSpace(m.input.Value()) == "" {
			return m, tea.Quit
		}
		m.viewport.HalfPageDown()
		if m.viewport.AtBottom() {
			m.hasUnseenOutput = false
		}
		return m, nil
	}

	if m.busy {
		// While busy, allow arrow-key scrolling of the conversation!
		switch msg.Code {
		case tea.KeyUp:
			m.viewport.ScrollUp(2)
		case tea.KeyDown:
			m.viewport.ScrollDown(2)
			if m.viewport.AtBottom() {
				m.hasUnseenOutput = false
			}
		}
		return m, nil
	}

	// 3. Floating autocomplete popup navigation & completion (commands OR command arguments).
	if m.hasPopup() {
		total := m.popupLen()
		switch msg.Code {
		case tea.KeyUp:
			if m.popupIndex > 0 {
				m.popupIndex--
			} else {
				m.popupIndex = total - 1
			}
			m.popupOffset = adjustPopupScroll(m.popupIndex, m.popupOffset, maxPopupRows)
			return m, nil
		case tea.KeyDown:
			m.popupIndex = (m.popupIndex + 1) % total
			m.popupOffset = adjustPopupScroll(m.popupIndex, m.popupOffset, maxPopupRows)
			return m, nil
		case tea.KeyTab:
			m.applySelectedPopupCompletion()
			return m, nil
		}
	}

	// 4. Fallback Tab argument completion when popup was dismissed with Esc.
	if msg.Code == tea.KeyTab {
		raw := m.input.Value()
		if strings.HasPrefix(raw, "/") && strings.ContainsRune(raw, ' ') && !strings.ContainsRune(raw, '\n') {
			cmd, arg, _ := strings.Cut(raw, " ")
			prefix := strings.TrimLeft(arg, " ")
			cands := m.ctrl.CompleteArg(strings.ToLower(cmd), prefix)
			if len(cands) > 0 {
				m.input.SetValue(cmd + " " + cands[0])
				m.input.CursorEnd()
				m.syncInputHeightAndPopup()
			}
			return m, nil
		}
	}

	// 5. Prompt history browsing when input is a single line and no popup is open.
	if !strings.ContainsRune(m.input.Value(), '\n') && !m.hasPopup() {
		if msg.Code == tea.KeyUp && len(m.history) > 0 {
			if m.historyIdx == -1 {
				m.historyDraft = m.input.Value()
				m.historyIdx = len(m.history) - 1
			} else if m.historyIdx > 0 {
				m.historyIdx--
			}
			m.input.SetValue(m.history[m.historyIdx])
			m.input.CursorEnd()
			m.syncInputHeightAndPopup()
			return m, nil
		}
		if msg.Code == tea.KeyDown && m.historyIdx != -1 {
			if m.historyIdx+1 < len(m.history) {
				m.historyIdx++
				m.input.SetValue(m.history[m.historyIdx])
			} else {
				m.historyIdx = -1
				m.input.SetValue(m.historyDraft)
			}
			m.input.CursorEnd()
			m.syncInputHeightAndPopup()
			return m, nil
		}
	}

	// 6. Submit on bare Enter (Ctrl+J / Alt+Enter handled by textarea InsertNewline).
	if msg.Code == tea.KeyEnter && !msg.Mod.Contains(tea.ModAlt) {
		val := strings.TrimSpace(m.input.Value())
		if len(m.popupMatches) > 0 && strings.HasPrefix(val, "/") && !strings.ContainsRune(val, ' ') {
			chosen := m.popupMatches[m.popupIndex]
			if val != chosen.Name {
				if chosen.ArgsHint != "" && !strings.HasPrefix(chosen.ArgsHint, "[") {
					m.input.SetValue(chosen.Name + " ")
					m.input.CursorEnd()
					m.syncInputHeightAndPopup()
					return m, nil
				}
				val = chosen.Name
			}
		} else if len(m.popupArgs) > 0 && m.popupIndex < len(m.popupArgs) {
			chosenArg := m.popupArgs[m.popupIndex]
			val = m.popupArgCmd + " " + chosenArg
		}
		return m.submitInput(val)
	}

	// 7. Delegate remaining keys to textarea.
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.syncInputHeightAndPopup()
	return m, cmd
}

const maxPopupRows = 8

func (m *chatModel) hasPopup() bool {
	return len(m.popupMatches) > 0 || len(m.popupArgs) > 0
}

func (m *chatModel) popupLen() int {
	if len(m.popupMatches) > 0 {
		return len(m.popupMatches)
	}
	return len(m.popupArgs)
}

func (m *chatModel) clearPopup() {
	m.popupMatches = nil
	m.popupArgs = nil
	m.popupArgCmd = ""
	m.popupIndex = 0
	m.popupOffset = 0
}

func (m *chatModel) applySelectedPopupCompletion() {
	if len(m.popupMatches) > 0 && m.popupIndex < len(m.popupMatches) {
		chosen := m.popupMatches[m.popupIndex]
		val := chosen.Name
		if chosen.ArgsHint != "" {
			val += " "
		}
		m.input.SetValue(val)
		m.input.CursorEnd()
		m.syncInputHeightAndPopup()
		return
	}
	if len(m.popupArgs) > 0 && m.popupIndex < len(m.popupArgs) {
		chosen := m.popupArgs[m.popupIndex]
		m.input.SetValue(m.popupArgCmd + " " + chosen)
		m.input.CursorEnd()
		m.clearPopup()
		m.relayout(false)
	}
}

func (m *chatModel) resolveApproval(dec approvalDecision) {
	if m.pendingApproval == nil {
		return
	}
	ch := m.pendingApproval.reply
	m.pendingApproval = nil
	m.relayout(false)
	select {
	case ch <- dec:
	default:
	}
}

func (m *chatModel) submitInput(raw string) (tea.Model, tea.Cmd) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return m, nil
	}

	m.recordHistory(text)
	m.input.Reset()
	m.historyIdx = -1
	m.historyDraft = ""
	m.clearPopup()
	m.syncInputHeightAndPopup()

	if strings.HasPrefix(text, "/") {
		res := m.ctrl.HandleCommand(m.rootCtx, text)
		if res.Quit {
			return m, tea.Quit
		}
		if res.ReplaceBlocks != nil {
			m.blocks = res.ReplaceBlocks
		} else if res.ClearHistory {
			m.blocks = nil
		}
		if strings.TrimSpace(res.Output) != "" {
			if res.IsError || res.IsSuccess {
				m.blocks = append(m.blocks, Block{
					Kind:      BlockNotice,
					Body:      res.Output,
					IsError:   res.IsError,
					IsSuccess: res.IsSuccess,
				})
			} else {
				m.blocks = append(m.blocks, Block{
					Kind:  BlockSystem,
					Title: text,
					Body:  res.Output,
					Done:  true,
				})
			}
		}
		if len(res.Blocks) > 0 {
			m.blocks = append(m.blocks, res.Blocks...)
		}
		if res.TriggerTurn != "" {
			display := res.DisplayPrompt
			if display == "" {
				display = text
			}
			return m.startTurn(display, res.TriggerTurn, res.AttachedImages)
		}
		m.relayout(true)
		return m, nil
	}

	status := m.ctrl.Status()
	return m.startTurn(text, text, status.PendingImages)
}

func (m *chatModel) startTurn(displayText, promptText string, images []string) (tea.Model, tea.Cmd) {
	m.blocks = append(m.blocks, Block{
		Kind:   BlockUser,
		Body:   displayText,
		Images: append([]string(nil), images...),
		Done:   true,
	})
	m.busy = true
	m.busyLabel = "Thinking..."
	m.turnStartedAt = time.Now()
	m.turnUsage = llm.Usage{}
	m.activeAssistIndex = -1
	m.activeThinkIndex = -1
	m.dirtyStream = false
	m.input.Blur()
	m.relayout(true)

	turnCtx, cancel := context.WithCancel(m.rootCtx)
	m.cancelTurn = cancel

	obs := &tuiObserver{program: m.program}
	approver := m.approver

	go func() {
		defer cancel()
		err := m.ctrl.RunTurn(turnCtx, promptText, obs, approver)
		if m.program != nil {
			m.program.Send(turnFinishedMsg{err: err})
		}
	}()

	return m, tea.Batch(
		m.spin.Tick,
		tea.Tick(80*time.Millisecond, func(time.Time) tea.Msg {
			return streamRenderTick{}
		}),
	)
}

func (m *chatModel) appendThinking(delta string) {
	if m.activeThinkIndex >= 0 && m.activeThinkIndex < len(m.blocks) {
		m.blocks[m.activeThinkIndex].Body += delta
		return
	}
	m.blocks = append(m.blocks, Block{
		Kind:      BlockThinking,
		Body:      delta,
		StartedAt: time.Now(),
		Done:      false,
	})
	m.activeThinkIndex = len(m.blocks) - 1
	m.busyLabel = "Thinking..."
}

func (m *chatModel) appendAssistantText(delta string) {
	if m.activeThinkIndex >= 0 && m.activeThinkIndex < len(m.blocks) {
		tb := &m.blocks[m.activeThinkIndex]
		tb.Done = true
		if !tb.StartedAt.IsZero() {
			tb.Duration = time.Since(tb.StartedAt)
		}
		m.activeThinkIndex = -1
	}
	if m.activeAssistIndex >= 0 && m.activeAssistIndex < len(m.blocks) {
		m.blocks[m.activeAssistIndex].Body += delta
		return
	}
	st := m.ctrl.Status()
	m.blocks = append(m.blocks, Block{
		Kind:      BlockAssistant,
		ModelName: st.Model,
		Body:      delta,
		Done:      false,
	})
	m.activeAssistIndex = len(m.blocks) - 1
	m.busyLabel = "Generating..."
}

func (m *chatModel) finalizeActiveStreamingBlocks() {
	if m.activeThinkIndex >= 0 && m.activeThinkIndex < len(m.blocks) {
		tb := &m.blocks[m.activeThinkIndex]
		tb.Done = true
		if !tb.StartedAt.IsZero() && tb.Duration == 0 {
			tb.Duration = time.Since(tb.StartedAt)
		}
		m.activeThinkIndex = -1
	}
	if m.activeAssistIndex >= 0 && m.activeAssistIndex < len(m.blocks) {
		ab := &m.blocks[m.activeAssistIndex]
		ab.Done = true
		ab.cachedWidth = 0
		ab.cachedBodyLen = 0
		m.activeAssistIndex = -1
	}
}

func (m *chatModel) syncInputHeightAndPopup() {
	val := m.input.Value()
	lines := estimateVisualLines(val, max(20, m.input.Width()-2))
	if lines < 1 {
		lines = 1
	}
	if lines > 6 {
		lines = 6
	}
	prevH := m.input.Height()
	if prevH != lines {
		m.input.SetHeight(lines)
	}

	prevPopupLen := m.popupLen()
	var (
		cmdMatches []SlashCommand
		argMatches []string
		argCmd     string
	)
	if strings.HasPrefix(val, "/") && !strings.ContainsRune(val, '\n') {
		if !strings.ContainsRune(val, ' ') {
			q := strings.ToLower(val)
			for _, c := range m.ctrl.Commands() {
				if strings.HasPrefix(strings.ToLower(c.Name), q) {
					cmdMatches = append(cmdMatches, c)
				}
			}
			// Fall back to substring match if prefix finds nothing (e.g. "/us" or "/log").
			if len(cmdMatches) == 0 && len(q) > 1 {
				needle := q[1:]
				for _, c := range m.ctrl.Commands() {
					if strings.Contains(strings.ToLower(c.Name), needle) {
						cmdMatches = append(cmdMatches, c)
					}
				}
			}
		} else {
			cmd, rest, _ := strings.Cut(val, " ")
			// Show argument popup while editing the first argument token (no extra spaces yet).
			if !strings.ContainsRune(strings.TrimLeft(rest, " "), ' ') {
				prefix := strings.TrimLeft(rest, " ")
				cands := m.ctrl.CompleteArg(strings.ToLower(cmd), prefix)
				if len(cands) > 0 && !(len(cands) == 1 && cands[0] == prefix) {
					argMatches = cands
					argCmd = cmd
				}
			}
		}
	}

	m.popupMatches = cmdMatches
	m.popupArgs = argMatches
	m.popupArgCmd = argCmd
	total := m.popupLen()
	if m.popupIndex >= total {
		m.popupIndex = 0
	}
	m.popupOffset = adjustPopupScroll(m.popupIndex, m.popupOffset, maxPopupRows)

	if prevH != lines || prevPopupLen != total {
		m.relayout(false)
	}
}

func (m *chatModel) innerWidth(isSetup bool) int {
	if isSetup {
		return max(24, m.width-2)
	}
	return max(24, m.width)
}

func (m *chatModel) innerHeight(isSetup bool) int {
	if isSetup {
		return max(6, m.height-2)
	}
	return max(6, m.height)
}

func (m *chatModel) relayout(forceBottom bool) {
	if !m.ready || m.width <= 0 || m.height <= 0 {
		return
	}
	st := m.ctrl.Status()
	isSetup := st.Mode == "setup"
	iw := m.innerWidth(isSetup)
	ih := m.innerHeight(isSetup)
	m.input.SetWidth(max(20, iw-4))

	headerH := lipgloss.Height(m.renderHeader(st, iw))
	approvalH := 0
	if m.pendingApproval != nil {
		approvalH = lipgloss.Height(m.renderApprovalCard(iw))
	}
	popupH := 0
	if m.hasPopup() && m.pendingApproval == nil {
		popupH = lipgloss.Height(m.renderSlashPopup(iw))
	}
	inputH := lipgloss.Height(m.renderInputArea(st, iw))
	footerH := lipgloss.Height(m.renderFooter(st, iw))

	vpHeight := ih - headerH - approvalH - popupH - inputH - footerH
	if vpHeight < 3 {
		vpHeight = 3
	}
	m.viewport.SetWidth(iw)
	m.viewport.SetHeight(vpHeight)
	m.refreshViewport(forceBottom, false)
}

func (m *chatModel) refreshViewport(forceBottom, newContent bool) {
	if !m.ready {
		return
	}
	wasAtBottom := forceBottom || m.viewport.AtBottom()
	isSetup := m.ctrl.Status().Mode == "setup"
	content := m.renderConversation(m.innerWidth(isSetup))
	m.viewport.SetContent(content)
	if wasAtBottom {
		m.viewport.GotoBottom()
		m.hasUnseenOutput = false
	} else if newContent {
		m.hasUnseenOutput = true
	}
}

func (m *chatModel) View() tea.View {
	var out string
	if !m.ready {
		out = "Initializing weft..."
	} else {
		st := m.ctrl.Status()
		isSetup := st.Mode == "setup"
		iw := m.innerWidth(isSetup)

		var sections []string
		sections = append(sections, m.renderHeader(st, iw))
		sections = append(sections, m.viewport.View())
		if m.pendingApproval != nil {
			sections = append(sections, m.renderApprovalCard(iw))
		} else if m.hasPopup() {
			sections = append(sections, m.renderSlashPopup(iw))
		}
		sections = append(sections, m.renderInputArea(st, iw))
		sections = append(sections, m.renderFooter(st, iw))
		content := lipgloss.JoinVertical(lipgloss.Left, sections...)
		if isSetup {
			out = m.theme.SetupOuterFrame.
				Width(m.width).
				Height(m.height).
				Render(content)
		} else {
			out = content
		}
	}
	v := tea.NewView(out)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

func (m *chatModel) renderHeader(st StatusSnapshot, iw int) string {
	ver := st.Version
	if ver == "" {
		ver = "0.1.0"
	}
	isSetup := st.Mode == "setup"

	badge := m.theme.ModeBadge.Render("CHAT")
	brandStyle := m.theme.Brand
	if isSetup {
		badge = m.theme.SetupBadge.Render("⚠ SETUP MODE")
		brandStyle = m.theme.SetupNotice
	}

	brandVer := brandStyle.Render("weft") + " " + m.theme.Muted.Render(ver)
	brandShort := brandStyle.Render("weft")

	var target string
	if isSetup {
		if st.Model != "" {
			target = m.theme.HeaderVal.Render(st.Model)
		}
	} else if st.Agent != "" {
		target = m.theme.HeaderVal.Render(st.Agent) + m.theme.Muted.Render(" · ") + m.theme.HeaderVal.Render(st.Model)
	} else if st.Model != "" {
		target = m.theme.HeaderVal.Render(st.Model)
	}

	var optBadges []string
	if st.Vision {
		optBadges = append(optBadges, m.theme.BadgeVision.Render("vision"))
	}
	if st.Thinking != "" && st.Thinking != "off" {
		optBadges = append(optBadges, m.theme.BadgeThink.Render("think:"+st.Thinking))
	}

	liveUsage := st.Usage
	if m.busy {
		liveUsage.Add(m.turnUsage)
	}

	var rightPrimary, rightUsage string
	if isSetup {
		rightPrimary = m.theme.SetupNotice.Render("Editing weft root")
	} else if st.User != "" {
		rightPrimary = m.theme.HeaderKey.Render("@" + st.User)
	}
	if liveUsage.InputTokens > 0 || liveUsage.OutputTokens > 0 {
		rightUsage = m.theme.BadgeUsage.Render(
			fmt.Sprintf("↑%s ↓%s", compactTokens(liveUsage.InputTokens), compactTokens(liveUsage.OutputTokens)),
		)
	}

	// Build single-line header with graceful width-aware priority trimming so headerH is always 2.
	avail := max(20, iw-2)
	joinNonEmpty := func(sep string, items ...string) string {
		var out []string
		for _, it := range items {
			if it != "" {
				out = append(out, it)
			}
		}
		return strings.Join(out, sep)
	}

	buildLeft := func(withVer, withBadges bool) string {
		items := make([]string, 0, 5)
		if withVer {
			items = append(items, brandVer)
		} else {
			items = append(items, brandShort)
		}
		items = append(items, badge)
		if target != "" {
			items = append(items, target)
		}
		if withBadges {
			items = append(items, optBadges...)
		}
		return joinNonEmpty(" ", items...)
	}

	left := buildLeft(true, true)
	right := joinNonEmpty("  ", rightPrimary, rightUsage)

	if lipgloss.Width(left)+2+lipgloss.Width(right) > avail && rightUsage != "" {
		// Try dropping version string first so usage stays visible when possible.
		altLeft := buildLeft(false, true)
		if lipgloss.Width(altLeft)+2+lipgloss.Width(right) <= avail {
			left = altLeft
		} else {
			right = rightPrimary
		}
	}
	if lipgloss.Width(left)+2+lipgloss.Width(right) > avail {
		left = buildLeft(false, true)
	}
	if lipgloss.Width(left)+2+lipgloss.Width(right) > avail {
		left = buildLeft(false, false)
	}
	if lipgloss.Width(left)+2+lipgloss.Width(right) > avail {
		right = ""
	}
	if lipgloss.Width(left) > avail {
		// Last-resort plain fallback for ultra-narrow terminals.
		left = truncateDisplayWidth(brandShort+" "+badge, avail)
	}

	line1 := left
	if right != "" {
		gap := avail - lipgloss.Width(left) - lipgloss.Width(right)
		if gap >= 2 {
			line1 = left + strings.Repeat(" ", gap) + right
		} else if gap >= 1 {
			line1 = left + " " + right
		}
	}

	headerStyle := m.theme.HeaderBar
	ruleStyle := m.theme.SubtleRule
	if isSetup {
		headerStyle = m.theme.SetupHeaderBar
		ruleStyle = m.theme.SetupRule
	}
	bar := headerStyle.Width(iw).MaxHeight(1).Render(line1)
	rule := ruleStyle.Render(strings.Repeat("─", max(1, iw)))
	return bar + "\n" + rule
}

func (m *chatModel) renderConversation(iw int) string {
	contentWidth := max(30, iw-4)
	if contentWidth > 110 {
		contentWidth = 110
	}

	var parts []string
	for i := range m.blocks {
		rendered := m.renderBlock(&m.blocks[i], contentWidth, iw)
		if rendered != "" {
			parts = append(parts, rendered)
		}
	}

	if m.busy && m.pendingApproval == nil {
		label := m.busyLabel
		if label == "" {
			label = "Working..."
		}
		elapsed := ""
		if !m.turnStartedAt.IsZero() {
			if d := time.Since(m.turnStartedAt); d >= time.Second {
				elapsed = " " + m.theme.ToolDuration.Render(formatCompactDuration(d))
			}
		}
		parts = append(parts, "  "+m.theme.ToolRunning.Render(m.spin.View()+" "+label)+elapsed+"  "+m.theme.Muted.Render("(Esc / Ctrl+C to cancel)"))
	}

	if len(parts) == 0 {
		return ""
	}
	return "\n" + strings.Join(parts, "\n\n") + "\n"
}

func (m *chatModel) renderBlock(b *Block, width, iw int) string {
	indent := "  "
	switch b.Kind {
	case BlockSystem:
		var sb strings.Builder
		if b.Title != "" {
			sb.WriteString(indent + m.theme.SystemLabel.Render(b.Title) + "\n")
		}
		bodyW := max(24, width-2)
		if b.cachedWidth != bodyW || b.cachedRender == "" {
			b.cachedRender = m.md.Render(b.Body, bodyW)
			b.cachedWidth = bodyW
			b.cachedBodyLen = len(b.Body)
		}
		sb.WriteString(indentLines(m.theme.SystemBar.Render(b.cachedRender), indent))
		return sb.String()

	case BlockDiagnostics:
		var sb strings.Builder
		if b.Title != "" {
			sb.WriteString(m.theme.ApprovalTitle.Render(b.Title) + "\n")
		}
		for _, d := range b.Diags {
			sev := m.theme.DiagWarn.Render("[warning]")
			if d.Severity == "error" {
				sev = m.theme.DiagErr.Render("[error]  ")
			}
			loc := ""
			if d.Location != "" {
				loc = m.theme.HeaderVal.Render(d.Location) + ": "
			}
			fmt.Fprintf(&sb, "%s %s%s\n", sev, loc, d.Message)
		}
		if b.Body != "" {
			sb.WriteString("\n" + m.theme.Muted.Render(b.Body))
		}
		box := m.theme.DiagBox.Width(min(width, max(30, iw-6))).Render(strings.TrimRight(sb.String(), "\n"))
		return indentLines(box, indent)

	case BlockUser:
		var sb strings.Builder
		header := m.theme.UserLabel.Render("You")
		if len(b.Images) > 0 {
			for _, img := range b.Images {
				header += "  " + m.theme.BadgeImage.Render("image: "+img)
			}
		}
		sb.WriteString(indent + header + "\n")
		body := lipgloss.NewStyle().Width(max(20, width-2)).Render(strings.TrimSpace(b.Body))
		sb.WriteString(indentLines(m.theme.UserBar.Render(body), indent))
		return sb.String()

	case BlockThinking:
		runeLen := len([]rune(strings.TrimSpace(b.Body)))
		dur := b.Duration
		if !b.Done && !b.StartedAt.IsZero() {
			dur = time.Since(b.StartedAt)
		}
		meta := fmt.Sprintf("%d chars", runeLen)
		if dur >= 200*time.Millisecond {
			meta = formatCompactDuration(dur) + " · " + meta
		}
		if !m.showThinking {
			status := fmt.Sprintf("✦ Thinking (%s · Ctrl+T to expand)", meta)
			if !b.Done {
				status = m.spin.View() + " " + status
			}
			return indent + m.theme.ThinkHeader.Render(status)
		}
		header := fmt.Sprintf("✦ Thinking (%s · Ctrl+T to collapse)", meta)
		if !b.Done {
			header = m.spin.View() + " " + header
		}
		wrapped := m.theme.ThinkBody.Width(max(20, width-2)).Render(strings.TrimSpace(b.Body))
		return indent + m.theme.ThinkHeader.Render(header) + "\n" + indentLines(m.theme.ThinkBar.Render(wrapped), indent)

	case BlockTool:
		summary := truncateSingleLine(b.Summary, max(30, width-12))
		if !b.Done {
			durStr := ""
			if !b.StartedAt.IsZero() {
				if d := time.Since(b.StartedAt); d >= time.Second {
					durStr = " " + m.theme.ToolDuration.Render(formatCompactDuration(d))
				}
			}
			return indent + m.theme.ToolRunning.Render(m.spin.View()+" "+summary) + durStr
		}
		icon := m.theme.ToolOK.Render("✓")
		previewStyle := m.theme.ToolPreview
		if b.IsError {
			icon = m.theme.ToolErr.Render("✗")
			previewStyle = m.theme.ToolErr
		}
		durStr := ""
		if b.Duration >= 50*time.Millisecond {
			durStr = " " + m.theme.ToolDuration.Render(formatCompactDuration(b.Duration))
		}
		line := indent + icon + " " + m.theme.ToolSummary.Render(summary) + durStr
		if b.Result != "" {
			line += "\n" + indent + "  " + previewStyle.Render(truncateSingleLine(b.Result, max(40, width-4)))
		}
		return line

	case BlockSubagent:
		prefix := fmt.Sprintf("↳ subagent[%d] %s", b.Depth, b.Title)
		if !b.Done {
			durStr := ""
			if !b.StartedAt.IsZero() {
				if d := time.Since(b.StartedAt); d >= time.Second {
					durStr = " " + m.theme.ToolDuration.Render(formatCompactDuration(d))
				}
			}
			return indent + m.theme.Subagent.Render(m.spin.View()+" "+prefix+": ") +
				m.theme.Muted.Render(truncateSingleLine(b.Summary, max(24, width-len(prefix)-14))) + durStr
		}
		durStr := ""
		if b.Duration >= 50*time.Millisecond {
			durStr = " " + m.theme.ToolDuration.Render(formatCompactDuration(b.Duration))
		}
		if b.IsError {
			return indent + m.theme.ToolErr.Render("✗ "+prefix+" failed: "+b.Result) + durStr
		}
		return indent + m.theme.ToolOK.Render("✓ "+prefix+" completed") + durStr

	case BlockAssistant:
		label := "Assistant"
		if b.ModelName != "" {
			label += " · " + b.ModelName
		}
		header := indent + m.theme.AssistantLabel.Render(label)
		if !b.Done {
			header += "  " + m.theme.Muted.Render(m.spin.View())
		}
		var rendered string
		if b.cachedWidth == width && b.cachedBodyLen == len(b.Body) && b.cachedRender != "" {
			rendered = b.cachedRender
		} else {
			rendered = m.md.Render(b.Body, width)
			b.cachedWidth = width
			b.cachedBodyLen = len(b.Body)
			b.cachedRender = rendered
		}
		if rendered == "" {
			return header
		}
		return header + "\n" + indentLines(rendered, indent)

	case BlockNotice:
		if b.IsError {
			return indent + m.theme.ErrorText.Render("✗ "+b.Body)
		}
		if b.IsSuccess {
			return indent + m.theme.SuccessText.Render("✓ "+b.Body)
		}
		return indent + m.theme.Muted.Render("• "+b.Body)
	}
	return ""
}

func (m *chatModel) renderApprovalCard(iw int) string {
	req := m.pendingApproval.req
	boxW := max(30, iw)
	var sb strings.Builder
	sb.WriteString(m.theme.ApprovalTitle.Render(fmt.Sprintf("Approval Required · %s", req.ToolName)))
	sb.WriteString("\n")
	sb.WriteString(m.theme.HeaderVal.Render(truncateSingleLine(req.Summary, max(24, boxW-4))))
	if strings.TrimSpace(req.Detail) != "" && req.Detail != req.Summary {
		sb.WriteString("\n" + m.styleApprovalDetail(req.Detail, boxW-4))
	}
	sb.WriteString("\n\n")
	sb.WriteString(m.theme.ApprovalKey.Render("y / Enter") + " Allow once   ")
	sb.WriteString(m.theme.ApprovalKey.Render("a") + " Always allow " + req.ToolName + "   ")
	sb.WriteString(m.theme.ApprovalKeyDeny.Render("n / Esc") + " Deny")
	return m.theme.ApprovalBox.Width(boxW).Render(sb.String())
}

func (m *chatModel) styleApprovalDetail(detail string, maxCols int) string {
	truncated := truncateMultiLine(detail, 8, maxCols)
	lines := strings.Split(truncated, "\n")
	mode := 0 // 0=neutral, -1=old/del, +1=new/add
	for i, l := range lines {
		switch {
		case l == "--- old ---":
			mode = -1
			lines[i] = m.theme.DiffDel.Render(l)
		case l == "+++ new +++":
			mode = 1
			lines[i] = m.theme.DiffAdd.Render(l)
		case mode == -1:
			lines[i] = m.theme.DiffDel.Render("− " + l)
		case mode == 1:
			lines[i] = m.theme.DiffAdd.Render("+ " + l)
		default:
			lines[i] = m.theme.Muted.Render(l)
		}
	}
	return strings.Join(lines, "\n")
}

func (m *chatModel) renderSlashPopup(iw int) string {
	boxW := max(30, iw)
	innerW := max(24, boxW-4)
	total := m.popupLen()
	visible := min(total, maxPopupRows)
	start := m.popupOffset
	if start+visible > total {
		start = max(0, total-visible)
	}
	end := min(total, start+visible)

	var lines []string
	if len(m.popupMatches) > 0 {
		nameCol := min(26, max(16, innerW/3))
		descCol := max(12, innerW-nameCol-4)
		for i := start; i < end; i++ {
			c := m.popupMatches[i]
			name := c.Name
			if c.ArgsHint != "" {
				name += " " + c.ArgsHint
			}
			padded := padDisplayRight(truncateDisplayWidth(name, nameCol), nameCol)
			cursor := "  "
			nameStyled := m.theme.PopupItem.Render(padded)
			if i == m.popupIndex {
				cursor = m.theme.PopupSelected.Render("▸ ")
				nameStyled = m.theme.PopupSelected.Render(padded)
			}
			desc := m.theme.PopupDesc.Render(truncateDisplayWidth(c.Description, descCol))
			lines = append(lines, cursor+nameStyled+" "+desc)
		}
	} else if len(m.popupArgs) > 0 {
		for i := start; i < end; i++ {
			arg := m.popupArgs[i]
			cursor := "  "
			itemStyled := m.theme.PopupItem.Render(truncateDisplayWidth(arg, innerW-4))
			if i == m.popupIndex {
				cursor = m.theme.PopupSelected.Render("▸ ")
				itemStyled = m.theme.PopupSelected.Render(truncateDisplayWidth(arg, innerW-4))
			}
			lines = append(lines, cursor+itemStyled)
		}
	}

	if total > maxPopupRows {
		scrollInfo := fmt.Sprintf("  %d/%d", m.popupIndex+1, total)
		if start > 0 {
			scrollInfo += " · ↑ more"
		}
		if end < total {
			scrollInfo += " · ↓ more"
		}
		lines = append(lines, m.theme.PopupCount.Render(scrollInfo))
	}

	return m.theme.PopupBox.Width(boxW).Render(strings.Join(lines, "\n"))
}

func (m *chatModel) renderInputArea(st StatusSnapshot, iw int) string {
	boxW := max(24, iw)
	content := m.input.View()
	if len(st.PendingImages) > 0 {
		var badges []string
		for _, img := range st.PendingImages {
			badges = append(badges, m.theme.BadgeImage.Render("attached: "+img))
		}
		content = strings.Join(badges, " ") + "\n" + content
	}
	if m.busy {
		return m.theme.InputBoxBusy.Width(boxW).Render(content)
	}
	if st.Mode == "setup" {
		return m.theme.SetupInputBox.Width(boxW).Render(content)
	}
	return m.theme.InputBoxFocused.Width(boxW).Render(content)
}

func (m *chatModel) renderFooter(st StatusSnapshot, iw int) string {
	type hintPair struct {
		key   string
		label string
	}
	var pairs []hintPair
	switch {
	case m.pendingApproval != nil:
		pairs = []hintPair{
			{"y/Enter", "allow"},
			{"a", "always"},
			{"n/Esc", "deny"},
			{"PgUp/Dn", "scroll"},
		}
	case m.busy:
		pairs = []hintPair{
			{"Esc/Ctrl+C", "interrupt"},
			{"↑/↓", "scroll"},
			{"Ctrl+T", "thinking"},
		}
	case m.hasPopup():
		pairs = []hintPair{
			{"↑/↓", "select"},
			{"Tab", "complete"},
			{"Enter", "run"},
			{"Esc", "close"},
		}
	case st.Mode == "setup":
		pairs = []hintPair{
			{"Enter", "send"},
			{"Ctrl+J", "newline"},
			{"/fix", "resolve"},
			{"/check", "validate"},
			{"Ctrl+T", "thinking"},
			{"Ctrl+D", "exit"},
		}
	default:
		pairs = []hintPair{
			{"Enter", "send"},
			{"Ctrl+J", "newline"},
			{"↑/↓", "history"},
			{"Ctrl+T", "thinking"},
			{"PgUp/Dn", "scroll"},
			{"/help", "commands"},
			{"Ctrl+D", "quit"},
		}
	}

	right := ""
	if m.hasUnseenOutput && !m.viewport.AtBottom() {
		right = m.theme.ScrollNotice.Render("↓ New output (End)") + " "
	} else if m.viewport.TotalLineCount() > m.viewport.Height() {
		pct := int(m.viewport.ScrollPercent() * 100)
		right = m.theme.Muted.Render(fmt.Sprintf("%d%% ", pct))
	}

	maxLeftW := iw - lipgloss.Width(right) - 2
	if maxLeftW < 12 {
		right = ""
		maxLeftW = max(12, iw-1)
	}

	sep := m.theme.Footer.Render(" · ")
	var built strings.Builder
	built.WriteByte(' ')
	if st.Mode == "setup" && m.pendingApproval == nil && !m.busy && !m.hasPopup() {
		tag := m.theme.SetupNotice.Render("SETUP") + sep
		if lipgloss.Width(tag) < maxLeftW {
			built.WriteString(tag)
		}
	}
	for i, p := range pairs {
		seg := m.theme.FooterKey.Render(p.key) + m.theme.Footer.Render(" "+p.label)
		if i > 0 {
			seg = sep + seg
		}
		if lipgloss.Width(built.String())+lipgloss.Width(seg) > maxLeftW {
			break
		}
		built.WriteString(seg)
	}

	left := built.String()
	gap := iw - lipgloss.Width(left) - lipgloss.Width(right)
	if gap >= 1 && right != "" {
		return left + strings.Repeat(" ", gap) + right
	}
	return left
}

func (m *chatModel) loadHistory() {
	path := m.ctrl.HistoryFile()
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			m.history = append(m.history, s)
		}
	}
	if len(m.history) > 500 {
		m.history = m.history[len(m.history)-500:]
	}
}

func (m *chatModel) recordHistory(entry string) {
	// Store single-line summary in file history; keep full entry in memory.
	if len(m.history) == 0 || m.history[len(m.history)-1] != entry {
		m.history = append(m.history, entry)
	}
	path := m.ctrl.HistoryFile()
	if path == "" || strings.ContainsRune(entry, '\n') {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		_, _ = fmt.Fprintln(f, entry)
		_ = f.Close()
	}
}

func adjustPopupScroll(cursor, offset, maxRows int) int {
	if cursor < offset {
		return cursor
	}
	if cursor >= offset+maxRows {
		return cursor - maxRows + 1
	}
	return offset
}

func estimateVisualLines(val string, width int) int {
	if val == "" {
		return 1
	}
	if width < 10 {
		width = 10
	}
	total := 0
	for _, line := range strings.Split(val, "\n") {
		w := lipgloss.Width(line)
		if w == 0 {
			total++
		} else {
			total += (w + width - 1) / width
		}
	}
	return max(1, total)
}

func indentLines(s, prefix string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}

func truncateSingleLine(s string, maxChars int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " "))
	return truncateDisplayWidth(s, maxChars)
}

// truncateDisplayWidth truncates a plain (un-styled) string so its terminal cell width does not exceed maxW.
func truncateDisplayWidth(s string, maxW int) string {
	if maxW <= 0 || lipgloss.Width(s) <= maxW {
		return s
	}
	if maxW <= 3 {
		runes := []rune(s)
		if len(runes) > maxW {
			return string(runes[:maxW])
		}
		return s
	}
	target := maxW - 1 // reserve 1 cell for "…"
	var sb strings.Builder
	w := 0
	for _, r := range s {
		rw := lipgloss.Width(string(r))
		if w+rw > target {
			break
		}
		sb.WriteRune(r)
		w += rw
	}
	return sb.String() + "…"
}

// padDisplayRight pads a plain string with spaces to targetW terminal columns.
func padDisplayRight(s string, targetW int) string {
	w := lipgloss.Width(s)
	if w >= targetW {
		return s
	}
	return s + strings.Repeat(" ", targetW-w)
}

func truncateMultiLine(s string, maxLines, maxCols int) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], fmt.Sprintf("... (%d more lines)", len(lines)-maxLines))
	}
	for i, l := range lines {
		if maxCols > 8 {
			lines[i] = truncateDisplayWidth(l, maxCols)
		}
	}
	return strings.Join(lines, "\n")
}

func compactTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatCompactDuration(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	mins := int(d / time.Minute)
	secs := int((d % time.Minute) / time.Second)
	return fmt.Sprintf("%dm%02ds", mins, secs)
}
