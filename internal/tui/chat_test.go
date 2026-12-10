package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

type stubController struct {
	status   StatusSnapshot
	commands []SlashCommand
	blocks   []Block
	lastCmd  string
}

func (s *stubController) Status() StatusSnapshot   { return s.status }
func (s *stubController) Commands() []SlashCommand { return s.commands }
func (s *stubController) CompleteArg(cmd, prefix string) []string {
	if cmd == "/agent" && strings.HasPrefix("reviewer", prefix) {
		return []string{"reviewer"}
	}
	return nil
}
func (s *stubController) InitialBlocks() []Block { return s.blocks }
func (s *stubController) HistoryFile() string    { return "" }
func (s *stubController) HandleCommand(_ context.Context, line string) CommandResult {
	s.lastCmd = line
	if line == "/exit" {
		return CommandResult{Quit: true}
	}
	return CommandResult{Output: "Handled: `" + line + "`"}
}
func (s *stubController) RunTurn(context.Context, string, agent.Observer, tools.Approver) error {
	return nil
}

func TestMarkdownRendererAndOpenCodeFence(t *testing.T) {
	md := NewMarkdownRenderer(true)

	src := "# Title\n\nSome **bold** text and a table:\n\n| Col1 | Col2 |\n| --- | --- |\n| a | b |\n\n```go\nfunc main() {\n\tprintln(\"hi\")\n}\n```\n"
	out := md.Render(src, 80)
	if !strings.Contains(out, "Title") || !strings.Contains(out, "bold") || !strings.Contains(out, "main") {
		t.Fatalf("unexpected rendered markdown:\n%s", out)
	}

	// Streaming unclosed code fence should auto-close cleanly during preview
	open := "Here is code:\n```go\nfunc add(a, b int) int {"
	closed := closeOpenCodeFence(open)
	if !strings.HasSuffix(closed, "\n```") {
		t.Fatalf("expected unclosed fence to be closed, got:\n%s", closed)
	}
	streamOut := md.Render(open, 80)
	if !strings.Contains(streamOut, "add") {
		t.Fatalf("expected streaming code block to render cleanly, got:\n%s", streamOut)
	}
}

func TestChatModelLayoutPopupThinkingAndApproval(t *testing.T) {
	ctrl := &stubController{
		status: StatusSnapshot{
			Mode:     "setup",
			Version:  "0.1.0",
			Agent:    "weft-setup",
			Model:    "claude-sonnet",
			Vision:   true,
			Thinking: "medium",
			Usage:    llm.Usage{InputTokens: 1200, OutputTokens: 350},
		},
		commands: []SlashCommand{
			{Name: "/fix", ArgsHint: "[note]", Description: "Fix issues"},
			{Name: "/check", Description: "Validate config"},
			{Name: "/agent", ArgsHint: "[name]", Description: "Switch agent"},
		},
		blocks: []Block{
			{
				Kind:  BlockDiagnostics,
				Title: "Config Check · 1 Issue(s) Detected",
				Diags: []DiagItem{
					{Severity: "error", Location: "./agents/default.md", Message: "missing default model"},
				},
				Body: "Run /fix to resolve.",
				Done: true,
			},
		},
	}

	m := newChatModel(context.Background(), ctrl, true)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	view := m.View().Content
	if gotW, gotH := lipgloss.Width(view), lipgloss.Height(view); gotW != 100 || gotH != 30 {
		t.Fatalf("setup outer-framed view dimensions = %dx%d, want exact 100x30", gotW, gotH)
	}
	for _, want := range []string{"weft", "SETUP MODE", "Editing weft root", "claude-sonnet", "vision", "think:medium", "missing default model"} {
		if !strings.Contains(view, want) {
			t.Fatalf("initial view missing %q:\n%s", want, view)
		}
	}

	// Typing "/f" triggers slash popup matching "/fix"
	m.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	m.Update(tea.KeyPressMsg{Code: 'f', Text: "f"})
	if len(m.popupMatches) != 1 || m.popupMatches[0].Name != "/fix" {
		t.Fatalf("expected /fix popup match, got %+v", m.popupMatches)
	}
	// Tab completes "/fix "
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if m.input.Value() != "/fix " {
		t.Fatalf("expected '/fix ' after Tab, got %q", m.input.Value())
	}

	// Stream thinking, tool, inline approval, and assistant markdown
	m.busy = true
	m.Update(thinkingDeltaMsg{text: "Deep internal reasoning step."})
	m.Update(toolStartMsg{id: "t1", name: "write_file", summary: "write_file ./agents/default.md"})

	replyCh := make(chan approvalDecision, 1)
	m.Update(approvalRequestMsg{
		req:   tools.ApprovalRequest{ToolName: "write_file", Summary: "write_file ./agents/default.md"},
		reply: replyCh,
	})
	if !strings.Contains(m.View().Content, "Approval Required") {
		t.Fatalf("expected inline approval card in view")
	}
	// Press 'a' for always allow
	m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if dec := <-replyCh; dec != decisionAllowAlways {
		t.Fatalf("expected decisionAllowAlways, got %v", dec)
	}

	m.Update(toolResultMsg{id: "t1", name: "write_file", preview: "Wrote 120 bytes", isError: false})
	m.Update(textDeltaMsg{text: "## Updated\n\nAll **fixed**."})
	m.Update(turnFinishedMsg{})

	// By default thinking is collapsed
	collapsedView := m.View().Content
	if !strings.Contains(collapsedView, "Ctrl+T to expand") || strings.Contains(collapsedView, "Deep internal reasoning step.") {
		t.Fatalf("expected collapsed thinking block by default:\n%s", collapsedView)
	}
	// Press Ctrl+T to expand thinking block
	m.Update(tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	expandedView := m.View().Content
	if !strings.Contains(expandedView, "Deep internal reasoning step.") {
		t.Fatalf("expected expanded thinking block after Ctrl+T:\n%s", expandedView)
	}
}

func TestChatPopupScrollingArgumentCompletionAndNarrowLayout(t *testing.T) {
	cmds := make([]SlashCommand, 0, 12)
	for i := 1; i <= 12; i++ {
		cmds = append(cmds, SlashCommand{
			Name:        "/" + string(rune('a'+i-1)) + "cmd",
			ArgsHint:    "[arg]",
			Description: "Command description",
		})
	}
	cmds[0] = SlashCommand{Name: "/agent", ArgsHint: "[name]", Description: "Switch agent"}

	ctrl := &stubController{
		status: StatusSnapshot{
			Mode:     "setup",
			Version:  "0.1.0",
			Agent:    "weft-setup",
			Model:    "very-long-model-name-for-narrow-terminal",
			Vision:   true,
			Thinking: "high",
			Usage:    llm.Usage{InputTokens: 500, OutputTokens: 100},
		},
		commands: cmds,
	}

	m := newChatModel(context.Background(), ctrl, true)
	m.Update(tea.WindowSizeMsg{Width: 64, Height: 24})

	// Narrow terminal must still match exact outer-framed dimensions without header/footer wrapping.
	view := m.View().Content
	if gotW, gotH := lipgloss.Width(view), lipgloss.Height(view); gotW != 64 || gotH != 24 {
		t.Fatalf("narrow setup view dimensions = %dx%d, want exact 64x24", gotW, gotH)
	}

	// Open slash popup with 12 commands and navigate past the 8-row window to item 10.
	m.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	if len(m.popupMatches) != 12 {
		t.Fatalf("expected 12 popup matches, got %d", len(m.popupMatches))
	}
	for range 9 {
		m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if m.popupIndex != 9 || m.popupOffset == 0 {
		t.Fatalf("expected popup scrolled to index 9, got idx=%d offset=%d", m.popupIndex, m.popupOffset)
	}
	popView := m.View().Content
	if !strings.Contains(popView, "/jcmd") || !strings.Contains(popView, "10/12") {
		t.Fatalf("expected scrolled item /jcmd and counter 10/12 in popup:\n%s", popView)
	}

	// Argument completion popup: typing "/agent " shows "reviewer" and Tab completes it.
	m.input.SetValue("/agent ")
	m.syncInputHeightAndPopup()
	if len(m.popupArgs) != 1 || m.popupArgs[0] != "reviewer" {
		t.Fatalf("expected argument popup [reviewer], got %+v", m.popupArgs)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if m.input.Value() != "/agent reviewer" {
		t.Fatalf("expected '/agent reviewer' after Tab, got %q", m.input.Value())
	}

	// Live token usage updates during busy turn.
	m.busy = true
	m.Update(usageUpdateMsg{usage: llm.Usage{InputTokens: 1500, OutputTokens: 400}})
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	liveView := m.View().Content
	if !strings.Contains(liveView, "↑2.0k ↓500") {
		t.Fatalf("expected live accumulated token counter ↑2.0k ↓500 in header:\n%s", liveView)
	}

	// Nested 4-backtick fence closure test.
	nested := "````markdown\n```go\nfmt.Println()\n```\nmore"
	closed := closeOpenCodeFence(nested)
	if !strings.HasSuffix(closed, "\n````") {
		t.Fatalf("expected 4-backtick closing fence, got:\n%s", closed)
	}
}

func TestChatAuditUXShiftEnterPasteApprovalSafetyAndLightTheme(t *testing.T) {
	ctrl := &stubController{
		status: StatusSnapshot{
			Mode:    "chat",
			Version: "0.1.0",
			Agent:   "default",
			Model:   "test-model",
		},
		commands: []SlashCommand{
			{Name: "/help", Description: "Help"},
			{Name: "/tools", Description: "Tools"},
		},
	}

	m := newChatModel(context.Background(), ctrl, true)
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})

	// 1. Shift+Enter inserts newline without submitting; bare Enter submits.
	m.input.SetValue("line one")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	if m.busy || !strings.Contains(m.input.Value(), "\n") {
		t.Fatalf("expected Shift+Enter to insert newline without submitting, busy=%v val=%q", m.busy, m.input.Value())
	}

	// 2. PasteMsg updates input height and triggers slash popup.
	m.input.SetValue("")
	m.Update(tea.PasteMsg{Content: "/to"})
	if len(m.popupMatches) != 1 || m.popupMatches[0].Name != "/tools" {
		t.Fatalf("expected PasteMsg to trigger slash popup for /tools, got %+v", m.popupMatches)
	}

	// 3. Bash approval card ignores bare Enter (safety) and accepts 'e' toggle + 'y' allow.
	replyCh := make(chan approvalDecision, 1)
	m.pendingApproval = &approvalRequestMsg{
		req: tools.ApprovalRequest{
			ToolName: "bash",
			Summary:  "rm -rf build",
			Detail:   strings.Repeat("cmd line\n", 15),
		},
		reply: replyCh,
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	select {
	case dec := <-replyCh:
		t.Fatalf("bare Enter must not approve bash tool, got %v", dec)
	default:
	}
	m.Update(tea.KeyPressMsg{Code: 'e', Text: "e"})
	if !m.approvalExpanded {
		t.Fatalf("expected 'e' to expand approval detail")
	}
	m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	select {
	case dec := <-replyCh:
		if dec != decisionAllowOnce {
			t.Fatalf("expected decisionAllowOnce on 'y', got %v", dec)
		}
	default:
		t.Fatalf("expected 'y' to send approval decision")
	}

	// 4. Light-mode BackgroundColorMsg switches theme cleanly.
	m.Update(tea.BackgroundColorMsg{Color: lipgloss.Color("#FFFFFF")})
	if m.theme.IsDark {
		t.Fatalf("expected BackgroundColorMsg(#FFFFFF) to switch theme.IsDark=false")
	}
}
