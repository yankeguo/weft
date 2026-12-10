package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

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
	ClearHistory   bool     // Clears visible blocks before adding Output
	ReplaceBlocks  []Block  // Replaces entire conversation viewport (e.g. /resume)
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
	Done      bool
	Depth     int
	Diags     []DiagItem

	// Cached Glamour Markdown rendering for completed BlockAssistant / BlockSystem blocks.
	cachedWidth  int
	cachedRender string
}

// DiagItem represents a structured diagnostic line rendered inside a BlockDiagnostics card.
type DiagItem struct {
	Severity string // "error" | "warning"
	Location string
	Message  string
}

// Run launches the full-screen Bubble Tea TUI for the provided Controller.
func Run(ctx context.Context, ctrl Controller) error {
	// Detect dark/light terminal background ONCE before entering Bubble Tea alt-screen
	// so Glamour never issues competing OSC 11 terminal queries mid-session.
	isDark := lipgloss.HasDarkBackground()

	m := newChatModel(ctx, ctrl, isDark)
	prog := tea.NewProgram(
		m,
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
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
			preview: summarizeResult(res),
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
	cancelTurn        context.CancelFunc
	dirtyStream       bool
	hasUnseenOutput   bool
	lastCtrlCAt       time.Time
	activeAssistIndex int
	activeThinkIndex  int

	// Pending inline approval prompt
	pendingApproval *approvalRequestMsg

	// Slash command autocomplete popup state
	popupMatches []SlashCommand
	popupIndex   int

	// Prompt input history
	history      []string
	historyIdx   int
	historyDraft string
}

func newChatModel(ctx context.Context, ctrl Controller, isDark bool) *chatModel {
	ta := textarea.New()
	ta.Placeholder = "Ask anything, or type / for commands..."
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
		theme:             DefaultTheme(),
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
	return tea.Batch(textarea.Blink, m.spin.Tick)
}

func (m *chatModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if !m.ready {
			m.viewport = viewport.New(m.width, max(4, m.height-8))
			m.viewport.MouseWheelEnabled = true
			m.viewport.MouseWheelDelta = 3
			m.ready = true
		}
		m.relayout(true)
		return m, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		if m.busy {
			// Refresh spinning tool/subagent icons smoothly.
			m.refreshViewport(false)
		}
		return m, cmd

	case streamRenderTick:
		if !m.busy {
			return m, nil
		}
		if m.dirtyStream {
			m.dirtyStream = false
			m.refreshViewport(false)
		}
		return m, tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg {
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
			Kind:     BlockTool,
			ToolID:   msg.id,
			ToolName: msg.name,
			Summary:  msg.summary,
			Done:     false,
		})
		m.refreshViewport(false)
		return m, nil

	case toolResultMsg:
		updated := false
		for i := len(m.blocks) - 1; i >= 0; i-- {
			if m.blocks[i].Kind == BlockTool && m.blocks[i].ToolID == msg.id {
				m.blocks[i].Result = msg.preview
				m.blocks[i].IsError = msg.isError
				m.blocks[i].Done = true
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
		m.refreshViewport(false)
		return m, nil

	case subagentStartMsg:
		m.finalizeActiveStreamingBlocks()
		m.busyLabel = fmt.Sprintf("Subagent %s running...", msg.target)
		m.blocks = append(m.blocks, Block{
			Kind:    BlockSubagent,
			Title:   msg.target,
			Summary: msg.task,
			Depth:   msg.depth,
			Done:    false,
		})
		m.refreshViewport(false)
		return m, nil

	case subagentEndMsg:
		for i := len(m.blocks) - 1; i >= 0; i-- {
			if m.blocks[i].Kind == BlockSubagent && m.blocks[i].Title == msg.target && !m.blocks[i].Done {
				m.blocks[i].Done = true
				if msg.err != nil {
					m.blocks[i].IsError = true
					m.blocks[i].Result = msg.err.Error()
				}
				break
			}
		}
		m.busyLabel = "Generating..."
		m.refreshViewport(false)
		return m, nil

	case usageUpdateMsg:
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
		return m, nil

	case tea.MouseMsg:
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		if m.viewport.AtBottom() {
			m.hasUnseenOutput = false
		}
		return m, cmd

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	var cmd tea.Cmd
	if !m.busy && m.pendingApproval == nil {
		m.input, cmd = m.input.Update(msg)
	}
	return m, cmd
}

func (m *chatModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// 1. Inline tool approval card has top key priority.
	if m.pendingApproval != nil {
		switch strings.ToLower(msg.String()) {
		case "y", "enter":
			m.resolveApproval(decisionAllowOnce)
		case "a":
			m.resolveApproval(decisionAllowAlways)
		case "n", "esc":
			m.resolveApproval(decisionDeny)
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
		m.refreshViewport(false)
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
		m.refreshViewport(true)
		return m, nil
	case "esc":
		if m.busy {
			if m.cancelTurn != nil {
				m.cancelTurn()
			}
			return m, nil
		}
		if len(m.popupMatches) > 0 {
			m.popupMatches = nil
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
		switch msg.Type {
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

	// 3. Slash-command popup navigation & completion.
	if len(m.popupMatches) > 0 {
		switch msg.Type {
		case tea.KeyUp:
			if m.popupIndex > 0 {
				m.popupIndex--
			} else {
				m.popupIndex = len(m.popupMatches) - 1
			}
			return m, nil
		case tea.KeyDown:
			m.popupIndex = (m.popupIndex + 1) % len(m.popupMatches)
			return m, nil
		case tea.KeyTab:
			chosen := m.popupMatches[m.popupIndex]
			val := chosen.Name
			if chosen.ArgsHint != "" {
				val += " "
			}
			m.input.SetValue(val)
			m.input.CursorEnd()
			m.syncInputHeightAndPopup()
			return m, nil
		}
	}

	// 4. Tab argument completion for `/cmd arg...`
	if msg.Type == tea.KeyTab {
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

	// 5. Prompt history browsing when input is a single line.
	if !strings.ContainsRune(m.input.Value(), '\n') && len(m.popupMatches) == 0 {
		if msg.Type == tea.KeyUp && len(m.history) > 0 {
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
		if msg.Type == tea.KeyDown && m.historyIdx != -1 {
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
	if msg.Type == tea.KeyEnter && !msg.Alt {
		// If a slash popup is active and the input is a partial prefix (not yet an exact command),
		// auto-fill the highlighted command if it expects arguments, else execute it directly.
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
		}
		return m.submitInput(val)
	}

	// 7. Delegate remaining keys to textarea.
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.syncInputHeightAndPopup()
	return m, cmd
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
	m.popupMatches = nil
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
			if res.IsError {
				m.blocks = append(m.blocks, Block{
					Kind:    BlockNotice,
					Body:    res.Output,
					IsError: true,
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
		err := m.ctrl.RunTurn(turnCtx, promptText, obs, approver)
		if m.program != nil {
			m.program.Send(turnFinishedMsg{err: err})
		}
	}()

	return m, tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg {
		return streamRenderTick{}
	})
}

func (m *chatModel) appendThinking(delta string) {
	if m.activeThinkIndex >= 0 && m.activeThinkIndex < len(m.blocks) {
		m.blocks[m.activeThinkIndex].Body += delta
		return
	}
	m.blocks = append(m.blocks, Block{
		Kind: BlockThinking,
		Body: delta,
		Done: false,
	})
	m.activeThinkIndex = len(m.blocks) - 1
	m.busyLabel = "Thinking..."
}

func (m *chatModel) appendAssistantText(delta string) {
	if m.activeThinkIndex >= 0 && m.activeThinkIndex < len(m.blocks) {
		m.blocks[m.activeThinkIndex].Done = true
		m.activeThinkIndex = -1
	}
	if m.activeAssistIndex >= 0 && m.activeAssistIndex < len(m.blocks) {
		m.blocks[m.activeAssistIndex].Body += delta
		m.blocks[m.activeAssistIndex].cachedWidth = 0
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
		m.blocks[m.activeThinkIndex].Done = true
		m.activeThinkIndex = -1
	}
	if m.activeAssistIndex >= 0 && m.activeAssistIndex < len(m.blocks) {
		m.blocks[m.activeAssistIndex].Done = true
		m.blocks[m.activeAssistIndex].cachedWidth = 0
		m.activeAssistIndex = -1
	}
}

func (m *chatModel) syncInputHeightAndPopup() {
	val := m.input.Value()
	lines := strings.Count(val, "\n") + 1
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

	// Update slash-command autocomplete popup
	var matches []SlashCommand
	if strings.HasPrefix(val, "/") && !strings.ContainsRune(val, ' ') && !strings.ContainsRune(val, '\n') {
		q := strings.ToLower(val)
		for _, c := range m.ctrl.Commands() {
			if strings.HasPrefix(strings.ToLower(c.Name), q) {
				matches = append(matches, c)
			}
		}
	}
	prevPopupLen := len(m.popupMatches)
	m.popupMatches = matches
	if m.popupIndex >= len(matches) {
		m.popupIndex = 0
	}

	if prevH != lines || prevPopupLen != len(matches) {
		m.relayout(false)
	}
}

func (m *chatModel) isSetupMode() bool {
	return m.ctrl.Status().Mode == "setup"
}

func (m *chatModel) innerWidth() int {
	if m.isSetupMode() {
		return max(24, m.width-2)
	}
	return max(24, m.width)
}

func (m *chatModel) innerHeight() int {
	if m.isSetupMode() {
		return max(6, m.height-2)
	}
	return max(6, m.height)
}

func (m *chatModel) relayout(forceBottom bool) {
	if !m.ready || m.width <= 0 || m.height <= 0 {
		return
	}
	iw := m.innerWidth()
	ih := m.innerHeight()
	m.input.SetWidth(max(20, iw-6))

	headerH := lipgloss.Height(m.renderHeader())
	approvalH := 0
	if m.pendingApproval != nil {
		approvalH = lipgloss.Height(m.renderApprovalCard())
	}
	popupH := 0
	if len(m.popupMatches) > 0 && m.pendingApproval == nil {
		popupH = lipgloss.Height(m.renderSlashPopup())
	}
	inputH := lipgloss.Height(m.renderInputArea())
	footerH := lipgloss.Height(m.renderFooter())

	vpHeight := ih - headerH - approvalH - popupH - inputH - footerH
	if vpHeight < 3 {
		vpHeight = 3
	}
	m.viewport.Width = iw
	m.viewport.Height = vpHeight
	m.refreshViewport(forceBottom)
}

func (m *chatModel) refreshViewport(forceBottom bool) {
	if !m.ready {
		return
	}
	wasAtBottom := forceBottom || m.viewport.AtBottom()
	content := m.renderConversation()
	m.viewport.SetContent(content)
	if wasAtBottom {
		m.viewport.GotoBottom()
		m.hasUnseenOutput = false
	} else {
		m.hasUnseenOutput = true
	}
}

func (m *chatModel) View() string {
	if !m.ready {
		return "Initializing weft..."
	}
	var sections []string
	sections = append(sections, m.renderHeader())
	sections = append(sections, m.viewport.View())
	if m.pendingApproval != nil {
		sections = append(sections, m.renderApprovalCard())
	} else if len(m.popupMatches) > 0 {
		sections = append(sections, m.renderSlashPopup())
	}
	sections = append(sections, m.renderInputArea())
	sections = append(sections, m.renderFooter())
	content := lipgloss.JoinVertical(lipgloss.Left, sections...)
	if m.isSetupMode() {
		return m.theme.SetupOuterFrame.
			Width(m.innerWidth()).
			Height(m.innerHeight()).
			Render(content)
	}
	return content
}

func (m *chatModel) renderHeader() string {
	st := m.ctrl.Status()
	ver := st.Version
	if ver == "" {
		ver = "0.1.0"
	}
	iw := m.innerWidth()
	isSetup := st.Mode == "setup"

	badge := m.theme.ModeBadge.Render("CHAT")
	brandStyle := m.theme.Brand
	if isSetup {
		badge = m.theme.SetupBadge.Render("⚠ SETUP MODE")
		brandStyle = m.theme.SetupNotice
	}

	leftParts := []string{
		brandStyle.Render("weft") + " " + m.theme.Muted.Render(ver),
		badge,
	}
	if isSetup {
		if st.Model != "" {
			leftParts = append(leftParts, m.theme.HeaderVal.Render(st.Model))
		}
	} else if st.Agent != "" {
		leftParts = append(leftParts, m.theme.HeaderVal.Render(st.Agent)+m.theme.Muted.Render(" · ")+m.theme.HeaderVal.Render(st.Model))
	} else if st.Model != "" {
		leftParts = append(leftParts, m.theme.HeaderVal.Render(st.Model))
	}
	if st.Vision {
		leftParts = append(leftParts, m.theme.BadgeVision.Render("vision"))
	}
	if st.Thinking != "" && st.Thinking != "off" {
		leftParts = append(leftParts, m.theme.BadgeThink.Render("think:"+st.Thinking))
	}

	var rightParts []string
	if isSetup {
		rightParts = append(rightParts, m.theme.SetupNotice.Render("Editing weft root"))
	} else if st.User != "" {
		rightParts = append(rightParts, m.theme.HeaderKey.Render("@"+st.User))
	}
	if st.Usage.InputTokens > 0 || st.Usage.OutputTokens > 0 {
		rightParts = append(rightParts, m.theme.BadgeUsage.Render(
			fmt.Sprintf("in %s · out %s", compactTokens(st.Usage.InputTokens), compactTokens(st.Usage.OutputTokens)),
		))
	}

	left := strings.Join(leftParts, "  ")
	right := strings.Join(rightParts, "  ")

	avail := max(20, iw-2)
	// If combined right parts overflow narrow terminals, keep the first right item (e.g. "Editing weft root").
	if lipgloss.Width(left)+2+lipgloss.Width(right) > avail && len(rightParts) > 1 {
		right = rightParts[0]
	}
	gap := avail - lipgloss.Width(left) - lipgloss.Width(right)
	line1 := left
	if gap >= 2 && right != "" {
		line1 = left + strings.Repeat(" ", gap) + right
	} else if right != "" && lipgloss.Width(left)+2+lipgloss.Width(right) <= avail {
		line1 = left + "  " + right
	}

	headerStyle := m.theme.HeaderBar
	ruleStyle := m.theme.SubtleRule
	if isSetup {
		headerStyle = m.theme.SetupHeaderBar
		ruleStyle = m.theme.SetupRule
	}
	bar := headerStyle.Width(iw).Render(line1)
	rule := ruleStyle.Render(strings.Repeat("─", max(1, iw)))
	return bar + "\n" + rule
}

func (m *chatModel) renderConversation() string {
	iw := m.innerWidth()
	contentWidth := max(30, iw-4)
	if contentWidth > 110 {
		contentWidth = 110
	}

	var parts []string
	for i := range m.blocks {
		rendered := m.renderBlock(&m.blocks[i], contentWidth)
		if rendered != "" {
			parts = append(parts, rendered)
		}
	}

	if m.busy && m.pendingApproval == nil {
		label := m.busyLabel
		if label == "" {
			label = "Working..."
		}
		parts = append(parts, "  "+m.theme.ToolRunning.Render(m.spin.View()+" "+label)+"  "+m.theme.Muted.Render("(Esc / Ctrl+C to cancel)"))
	}

	if len(parts) == 0 {
		return ""
	}
	return "\n" + strings.Join(parts, "\n\n") + "\n"
}

func (m *chatModel) renderBlock(b *Block, width int) string {
	indent := "  "
	switch b.Kind {
	case BlockSystem:
		var sb strings.Builder
		if b.Title != "" {
			sb.WriteString(indent + m.theme.SystemLabel.Render(b.Title) + "\n")
		}
		if b.cachedWidth != width || b.cachedRender == "" {
			b.cachedRender = m.md.Render(b.Body, width)
			b.cachedWidth = width
		}
		sb.WriteString(indentLines(b.cachedRender, indent))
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
		box := m.theme.DiagBox.Width(min(width, max(30, m.innerWidth()-6))).Render(strings.TrimRight(sb.String(), "\n"))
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
		body := lipgloss.NewStyle().Width(width - 2).Render(strings.TrimSpace(b.Body))
		sb.WriteString(indentLines(m.theme.UserBar.Render(body), indent))
		return sb.String()

	case BlockThinking:
		runeLen := len([]rune(strings.TrimSpace(b.Body)))
		if !m.showThinking {
			status := fmt.Sprintf("✦ Thinking (%d chars · Ctrl+T to expand)", runeLen)
			if !b.Done {
				status = m.spin.View() + " " + status
			}
			return indent + m.theme.ThinkHeader.Render(status)
		}
		header := fmt.Sprintf("✦ Thinking (%d chars · Ctrl+T to collapse)", runeLen)
		if !b.Done {
			header = m.spin.View() + " " + header
		}
		wrapped := m.theme.ThinkBody.Width(width - 2).Render(strings.TrimSpace(b.Body))
		return indent + m.theme.ThinkHeader.Render(header) + "\n" + indentLines(m.theme.ThinkBar.Render(wrapped), indent)

	case BlockTool:
		if !b.Done {
			return indent + m.theme.ToolRunning.Render(m.spin.View()+" "+b.Summary)
		}
		icon := m.theme.ToolOK.Render("✓")
		previewStyle := m.theme.ToolPreview
		if b.IsError {
			icon = m.theme.ToolErr.Render("✗")
			previewStyle = m.theme.ToolErr
		}
		line := indent + icon + " " + m.theme.ToolSummary.Render(b.Summary)
		if b.Result != "" {
			line += "\n" + indent + "  " + previewStyle.Render(truncateSingleLine(b.Result, max(40, width-4)))
		}
		return line

	case BlockSubagent:
		prefix := fmt.Sprintf("↳ subagent[%d] %s", b.Depth, b.Title)
		if !b.Done {
			return indent + m.theme.Subagent.Render(m.spin.View()+" "+prefix+": ") + m.theme.Muted.Render(truncateSingleLine(b.Summary, 80))
		}
		if b.IsError {
			return indent + m.theme.ToolErr.Render("✗ "+prefix+" failed: "+b.Result)
		}
		return indent + m.theme.ToolOK.Render("✓ "+prefix+" completed")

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
		if b.Done && b.cachedWidth == width && b.cachedRender != "" {
			rendered = b.cachedRender
		} else {
			rendered = m.md.Render(b.Body, width)
			if b.Done {
				b.cachedWidth = width
				b.cachedRender = rendered
			}
		}
		if rendered == "" {
			return header
		}
		return header + "\n" + indentLines(rendered, indent)

	case BlockNotice:
		if b.IsError {
			return indent + m.theme.ErrorText.Render("✗ "+b.Body)
		}
		return indent + m.theme.Muted.Render("• "+b.Body)
	}
	return ""
}

func (m *chatModel) renderApprovalCard() string {
	req := m.pendingApproval.req
	boxW := max(30, m.innerWidth()-2)
	var sb strings.Builder
	sb.WriteString(m.theme.ApprovalTitle.Render(fmt.Sprintf("Approval Required · %s", req.ToolName)))
	sb.WriteString("\n")
	sb.WriteString(m.theme.HeaderVal.Render(req.Summary))
	if strings.TrimSpace(req.Detail) != "" && req.Detail != req.Summary {
		sb.WriteString("\n" + m.theme.Muted.Render(truncateMultiLine(req.Detail, 6, boxW-6)))
	}
	sb.WriteString("\n\n")
	sb.WriteString(m.theme.ApprovalKey.Render("y / Enter") + " Allow once   ")
	sb.WriteString(m.theme.ApprovalKey.Render("a") + " Always allow " + req.ToolName + "   ")
	sb.WriteString(m.theme.ApprovalKeyDeny.Render("n / Esc") + " Deny")
	return m.theme.ApprovalBox.Width(boxW).Render(sb.String())
}

func (m *chatModel) renderSlashPopup() string {
	boxW := max(30, m.innerWidth()-2)
	maxItems := min(len(m.popupMatches), 8)
	var lines []string
	for i := 0; i < maxItems; i++ {
		c := m.popupMatches[i]
		name := c.Name
		if c.ArgsHint != "" {
			name += " " + c.ArgsHint
		}
		cursor := "  "
		nameStyled := m.theme.PopupItem.Render(fmt.Sprintf("%-24s", name))
		if i == m.popupIndex {
			cursor = m.theme.PopupSelected.Render("▸ ")
			nameStyled = m.theme.PopupSelected.Render(fmt.Sprintf("%-24s", name))
		}
		desc := m.theme.PopupDesc.Render(truncateSingleLine(c.Description, max(20, boxW-32)))
		lines = append(lines, cursor+nameStyled+" "+desc)
	}
	return m.theme.PopupBox.Width(boxW).Render(strings.Join(lines, "\n"))
}

func (m *chatModel) renderInputArea() string {
	st := m.ctrl.Status()
	boxW := max(24, m.innerWidth()-2)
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
	if m.isSetupMode() {
		return m.theme.SetupInputBox.Width(boxW).Render(content)
	}
	return m.theme.InputBoxFocused.Width(boxW).Render(content)
}

func (m *chatModel) renderFooter() string {
	var hints string
	switch {
	case m.pendingApproval != nil:
		hints = "y/Enter allow once · a always allow tool · n/Esc deny"
	case m.busy:
		hints = "Esc/Ctrl+C interrupt · ↑/↓ or wheel scroll · Ctrl+T toggle thinking"
	case len(m.popupMatches) > 0:
		hints = "↑/↓ select command · Tab complete · Enter run · Esc close"
	case m.isSetupMode():
		hints = "SETUP MODE · Enter send · Ctrl+J newline · /fix · /check · Ctrl+T thinking · Ctrl+D exit"
	default:
		hints = "Enter send · Ctrl+J newline · ↑/↓ history · Ctrl+T thinking · PgUp/Dn scroll · /help · Ctrl+D quit"
	}

	left := " " + m.theme.Footer.Render(hints)
	right := ""
	if m.hasUnseenOutput && !m.viewport.AtBottom() {
		right = m.theme.ScrollNotice.Render("↓ New output (PgDn/End)") + " "
	} else if m.viewport.TotalLineCount() > m.viewport.Height {
		pct := int(m.viewport.ScrollPercent() * 100)
		right = m.theme.Muted.Render(fmt.Sprintf("%d%% ", pct))
	}

	gap := m.innerWidth() - lipgloss.Width(left) - lipgloss.Width(right)
	if gap >= 2 && right != "" {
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

func summarizeResult(res tools.Result) string {
	var text string
	imgs := 0
	for _, p := range res.Parts {
		switch p.Type {
		case llm.PartText:
			if text == "" {
				text = p.Text
			}
		case llm.PartImage:
			imgs++
		}
	}
	s := truncateSingleLine(text, 140)
	if imgs > 0 {
		if s != "" {
			s += fmt.Sprintf(" (+%d image)", imgs)
		} else {
			s = fmt.Sprintf("+%d image", imgs)
		}
	}
	if s == "" {
		return "(empty)"
	}
	return s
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
	r := []rune(s)
	if len(r) > maxChars {
		return string(r[:maxChars]) + "..."
	}
	return s
}

func truncateMultiLine(s string, maxLines, maxCols int) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], fmt.Sprintf("... (%d more lines)", len(lines)-maxLines))
	}
	for i, l := range lines {
		r := []rune(l)
		if maxCols > 8 && len(r) > maxCols {
			lines[i] = string(r[:maxCols-3]) + "..."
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
