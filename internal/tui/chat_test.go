package tui

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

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

func (s *stubController) Status() StatusSnapshot  { return s.status }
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

	view := m.View()
	if gotW, gotH := lipgloss.Width(view), lipgloss.Height(view); gotW != 100 || gotH != 30 {
		t.Fatalf("setup outer-framed view dimensions = %dx%d, want exact 100x30", gotW, gotH)
	}
	for _, want := range []string{"weft", "SETUP MODE", "Editing weft root", "claude-sonnet", "vision", "think:medium", "missing default model"} {
		if !strings.Contains(view, want) {
			t.Fatalf("initial view missing %q:\n%s", want, view)
		}
	}

	// Typing "/f" triggers slash popup matching "/fix"
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/f")})
	if len(m.popupMatches) != 1 || m.popupMatches[0].Name != "/fix" {
		t.Fatalf("expected /fix popup match, got %+v", m.popupMatches)
	}
	// Tab completes "/fix "
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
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
	if !strings.Contains(m.View(), "Approval Required") {
		t.Fatalf("expected inline approval card in view")
	}
	// Press 'a' for always allow
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	if dec := <-replyCh; dec != decisionAllowAlways {
		t.Fatalf("expected decisionAllowAlways, got %v", dec)
	}

	m.Update(toolResultMsg{id: "t1", name: "write_file", preview: "Wrote 120 bytes", isError: false})
	m.Update(textDeltaMsg{text: "## Updated\n\nAll **fixed**."})
	m.Update(turnFinishedMsg{})

	// By default thinking is collapsed
	collapsedView := m.View()
	if !strings.Contains(collapsedView, "Ctrl+T to expand") || strings.Contains(collapsedView, "Deep internal reasoning step.") {
		t.Fatalf("expected collapsed thinking block by default:\n%s", collapsedView)
	}
	// Press Ctrl+T to expand thinking block
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlT})
	expandedView := m.View()
	if !strings.Contains(expandedView, "Deep internal reasoning step.") {
		t.Fatalf("expected expanded thinking block after Ctrl+T:\n%s", expandedView)
	}
}
