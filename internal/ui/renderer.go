package ui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

const (
	ansiReset  = "\x1b[0m"
	ansiDim    = "\x1b[2m"
	ansiItalic = "\x1b[3m"
	ansiBold   = "\x1b[1m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
)

type renderSection int

const (
	sectionIdle renderSection = iota
	sectionThinking
	sectionText
	sectionTool
)

// TerminalRenderer streams thinking, text, tool calls, and usage cleanly to terminal writers.
type TerminalRenderer struct {
	Out       io.Writer // Assistant text output (typically os.Stdout)
	StatusOut io.Writer // Thinking, tools, and usage output (os.Stdout in REPL, os.Stderr in piped run)
	Color     bool
	ShowUsage bool

	mu                sync.Mutex
	section           renderSection
	thinkingStyled    bool
	outEndsNewline    bool
	statusEndsNewline bool
	outHasText        bool
	turnUsage         llm.Usage
	hasTurnUsage      bool
	toolStarts        map[string]time.Time
	subagentStarts    map[string][]time.Time
}

// NewTerminalRenderer creates a renderer auto-detecting TTY color support.
func NewTerminalRenderer(out, statusOut io.Writer, showUsage bool) *TerminalRenderer {
	if statusOut == nil {
		statusOut = out
	}
	return &TerminalRenderer{
		Out:               out,
		StatusOut:         statusOut,
		Color:             shouldUseColor(statusOut),
		ShowUsage:         showUsage,
		outEndsNewline:    true,
		statusEndsNewline: true,
		toolStarts:        make(map[string]time.Time),
		subagentStarts:    make(map[string][]time.Time),
	}
}

func shouldUseColor(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func (r *TerminalRenderer) style(code, s string) string {
	if !r.Color {
		return s
	}
	return code + s + ansiReset
}

func (r *TerminalRenderer) ensureOutNewline() {
	if !r.outEndsNewline {
		_, _ = io.WriteString(r.Out, "\n")
		r.outEndsNewline = true
		if r.Out == r.StatusOut {
			r.statusEndsNewline = true
		}
	}
}

func (r *TerminalRenderer) ensureStatusNewline() {
	if !r.statusEndsNewline || (r.section == sectionText && !r.outEndsNewline) {
		_, _ = io.WriteString(r.StatusOut, "\n")
		r.statusEndsNewline = true
		if r.Out == r.StatusOut {
			r.outEndsNewline = true
		}
	}
}

func (r *TerminalRenderer) closeThinkingStyle() {
	if r.thinkingStyled {
		_, _ = io.WriteString(r.StatusOut, ansiReset)
		r.thinkingStyled = false
	}
}

func (r *TerminalRenderer) OnThinkingDelta(text string) {
	if text == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.section != sectionThinking {
		r.ensureStatusNewline()
		_, _ = io.WriteString(r.StatusOut, r.style(ansiDim+ansiItalic, "thinking:")+"\n")
		if r.Color {
			_, _ = io.WriteString(r.StatusOut, ansiDim+ansiItalic)
			r.thinkingStyled = true
		}
		r.section = sectionThinking
		r.statusEndsNewline = true
		if r.Out == r.StatusOut {
			r.outEndsNewline = true
		}
	}
	_, _ = io.WriteString(r.StatusOut, text)
	r.statusEndsNewline = strings.HasSuffix(text, "\n")
	if r.Out == r.StatusOut {
		r.outEndsNewline = r.statusEndsNewline
	}
}

func (r *TerminalRenderer) OnTextDelta(text string) {
	if text == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.section != sectionText {
		r.closeThinkingStyle()
		if r.section == sectionThinking || r.section == sectionTool {
			r.ensureStatusNewline()
			if r.Out == r.StatusOut {
				_, _ = io.WriteString(r.Out, "\n")
				r.outEndsNewline = true
				r.statusEndsNewline = true
			} else if r.outHasText {
				// Separate pre-tool and post-tool stdout chunks cleanly when Out != StatusOut.
				r.ensureOutNewline()
				_, _ = io.WriteString(r.Out, "\n")
				r.outEndsNewline = true
			}
		}
		r.section = sectionText
	}
	_, _ = io.WriteString(r.Out, text)
	r.outHasText = true
	r.outEndsNewline = strings.HasSuffix(text, "\n")
	if r.Out == r.StatusOut {
		r.statusEndsNewline = r.outEndsNewline
	}
}

func (r *TerminalRenderer) OnToolCallStart(id string, _ string, summary string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.closeThinkingStyle()
	if r.toolStarts == nil {
		r.toolStarts = make(map[string]time.Time)
	}
	r.toolStarts[id] = time.Now()
	r.ensureStatusNewline()
	r.section = sectionTool
	fmt.Fprintf(r.StatusOut, "%s %s\n", r.style(ansiCyan+ansiBold, "▸"), r.style(ansiCyan, summary))
	r.statusEndsNewline = true
	if r.Out == r.StatusOut {
		r.outEndsNewline = true
	}
}

func (r *TerminalRenderer) OnToolCallResult(id string, _ string, res tools.Result) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var durTag string
	if started, ok := r.toolStarts[id]; ok {
		delete(r.toolStarts, id)
		if d := time.Since(started); d >= 50*time.Millisecond {
			durTag = " " + r.style(ansiDim, "("+formatDuration(d)+")")
		}
	}

	preview := tools.SummarizeParts(res.Parts, 140)
	if res.IsError {
		fmt.Fprintf(r.StatusOut, "  %s %s%s\n", r.style(ansiRed, "✗"), r.style(ansiRed, preview), durTag)
	} else {
		fmt.Fprintf(r.StatusOut, "  %s %s%s\n", r.style(ansiGreen, "✓"), r.style(ansiDim, preview), durTag)
	}
	r.statusEndsNewline = true
	if r.Out == r.StatusOut {
		r.outEndsNewline = true
	}
}

func (r *TerminalRenderer) OnSubagentStart(targetAgent, task string, depth int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.closeThinkingStyle()
	if r.subagentStarts == nil {
		r.subagentStarts = make(map[string][]time.Time)
	}
	r.subagentStarts[targetAgent] = append(r.subagentStarts[targetAgent], time.Now())
	r.ensureStatusNewline()
	r.section = sectionTool
	fmt.Fprintf(r.StatusOut, "%s %s\n",
		r.style(ansiYellow+ansiBold, fmt.Sprintf("↳ subagent[%d] %s:", depth, targetAgent)),
		r.style(ansiDim, singleLine(task, 100)),
	)
	r.statusEndsNewline = true
	if r.Out == r.StatusOut {
		r.outEndsNewline = true
	}
}

func (r *TerminalRenderer) OnSubagentEnd(targetAgent string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var durTag string
	if starts := r.subagentStarts[targetAgent]; len(starts) > 0 {
		started := starts[len(starts)-1]
		if len(starts) == 1 {
			delete(r.subagentStarts, targetAgent)
		} else {
			r.subagentStarts[targetAgent] = starts[:len(starts)-1]
		}
		if d := time.Since(started); d >= 50*time.Millisecond {
			durTag = " " + r.style(ansiDim, "("+formatDuration(d)+")")
		}
	}
	if err != nil {
		fmt.Fprintf(r.StatusOut, "  %s subagent %s failed: %v%s\n", r.style(ansiRed, "✗"), targetAgent, err, durTag)
	} else {
		fmt.Fprintf(r.StatusOut, "  %s subagent %s finished%s\n", r.style(ansiGreen, "✓"), targetAgent, durTag)
	}
	r.statusEndsNewline = true
	if r.Out == r.StatusOut {
		r.outEndsNewline = true
	}
}

func (r *TerminalRenderer) OnUsage(u llm.Usage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.turnUsage.Add(u)
	r.hasTurnUsage = true
}

func (r *TerminalRenderer) OnTurnEnd(_ string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.closeThinkingStyle()
	r.ensureOutNewline()
	r.ensureStatusNewline()
	if r.ShowUsage && r.hasTurnUsage && (r.turnUsage.InputTokens > 0 || r.turnUsage.OutputTokens > 0) {
		var parts []string
		parts = append(parts, fmt.Sprintf("in=%d", r.turnUsage.InputTokens))
		parts = append(parts, fmt.Sprintf("out=%d", r.turnUsage.OutputTokens))
		if r.turnUsage.ThinkingTokens > 0 {
			parts = append(parts, fmt.Sprintf("thinking=%d", r.turnUsage.ThinkingTokens))
		}
		if r.turnUsage.CacheReadTokens > 0 {
			parts = append(parts, fmt.Sprintf("cache_read=%d", r.turnUsage.CacheReadTokens))
		}
		if r.turnUsage.CacheWriteTokens > 0 {
			parts = append(parts, fmt.Sprintf("cache_write=%d", r.turnUsage.CacheWriteTokens))
		}
		fmt.Fprintf(r.StatusOut, "%s\n", r.style(ansiDim, "[tokens: "+strings.Join(parts, " ")+"]"))
	}
	r.section = sectionIdle
	r.turnUsage = llm.Usage{}
	r.hasTurnUsage = false
	r.outHasText = false
	r.outEndsNewline = true
	r.statusEndsNewline = true
	clear(r.toolStarts)
	clear(r.subagentStarts)
}

// Reset cleans up state after an interrupted turn.
func (r *TerminalRenderer) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeThinkingStyle()
	r.ensureOutNewline()
	r.ensureStatusNewline()
	r.section = sectionIdle
	r.turnUsage = llm.Usage{}
	r.hasTurnUsage = false
	r.outHasText = false
	r.outEndsNewline = true
	r.statusEndsNewline = true
	clear(r.toolStarts)
	clear(r.subagentStarts)
}

func formatDuration(d time.Duration) string {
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

func singleLine(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	runes := []rune(s)
	if len(runes) > maxChars {
		return string(runes[:maxChars]) + "..."
	}
	return s
}
