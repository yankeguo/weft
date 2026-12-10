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

	mu            sync.Mutex
	section       renderSection
	lastCharNewln bool
	turnUsage     llm.Usage
	hasTurnUsage  bool
	toolStarts    map[string]time.Time
}

// NewTerminalRenderer creates a renderer auto-detecting TTY color support.
func NewTerminalRenderer(out, statusOut io.Writer, showUsage bool) *TerminalRenderer {
	if statusOut == nil {
		statusOut = out
	}
	return &TerminalRenderer{
		Out:           out,
		StatusOut:     statusOut,
		Color:         shouldUseColor(statusOut),
		ShowUsage:     showUsage,
		lastCharNewln: true,
		toolStarts:    make(map[string]time.Time),
	}
}

func shouldUseColor(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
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

func (r *TerminalRenderer) ensureNewline(w io.Writer) {
	if !r.lastCharNewln {
		_, _ = io.WriteString(w, "\n")
		r.lastCharNewln = true
	}
}

func (r *TerminalRenderer) OnThinkingDelta(text string) {
	if text == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.section != sectionThinking {
		r.ensureNewline(r.StatusOut)
		_, _ = io.WriteString(r.StatusOut, r.style(ansiDim+ansiItalic, "thinking:")+"\n")
		r.section = sectionThinking
		r.lastCharNewln = true
	}
	_, _ = io.WriteString(r.StatusOut, r.style(ansiDim+ansiItalic, text))
	r.lastCharNewln = strings.HasSuffix(text, "\n")
}

func (r *TerminalRenderer) OnTextDelta(text string) {
	if text == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.section != sectionText {
		if r.section == sectionThinking || r.section == sectionTool {
			r.ensureNewline(r.StatusOut)
			if r.Out == r.StatusOut {
				_, _ = io.WriteString(r.Out, "\n")
			}
		}
		r.section = sectionText
	}
	_, _ = io.WriteString(r.Out, text)
	r.lastCharNewln = strings.HasSuffix(text, "\n")
}

func (r *TerminalRenderer) OnToolCallStart(id string, _ string, summary string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.toolStarts == nil {
		r.toolStarts = make(map[string]time.Time)
	}
	r.toolStarts[id] = time.Now()
	r.ensureNewline(r.StatusOut)
	r.section = sectionTool
	fmt.Fprintf(r.StatusOut, "%s %s\n", r.style(ansiCyan+ansiBold, "▸"), r.style(ansiCyan, summary))
	r.lastCharNewln = true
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
	r.lastCharNewln = true
}

func (r *TerminalRenderer) OnSubagentStart(targetAgent, task string, depth int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.ensureNewline(r.StatusOut)
	r.section = sectionTool
	fmt.Fprintf(r.StatusOut, "%s %s\n",
		r.style(ansiYellow+ansiBold, fmt.Sprintf("↳ subagent[%d] %s:", depth, targetAgent)),
		r.style(ansiDim, singleLine(task, 100)),
	)
	r.lastCharNewln = true
}

func (r *TerminalRenderer) OnSubagentEnd(targetAgent string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err != nil {
		fmt.Fprintf(r.StatusOut, "  %s subagent %s failed: %v\n", r.style(ansiRed, "✗"), targetAgent, err)
	} else {
		fmt.Fprintf(r.StatusOut, "  %s subagent %s finished\n", r.style(ansiGreen, "✓"), targetAgent)
	}
	r.lastCharNewln = true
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

	if r.section == sectionText {
		r.ensureNewline(r.Out)
	} else {
		r.ensureNewline(r.StatusOut)
	}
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
		fmt.Fprintf(r.StatusOut, "%s\n", r.style(ansiDim, "[tokens: "+strings.Join(parts, " ")+"]"))
	}
	r.section = sectionIdle
	r.turnUsage = llm.Usage{}
	r.hasTurnUsage = false
	r.lastCharNewln = true
	clear(r.toolStarts)
}

// Reset cleans up state after an interrupted turn.
func (r *TerminalRenderer) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureNewline(r.StatusOut)
	r.section = sectionIdle
	r.turnUsage = llm.Usage{}
	r.hasTurnUsage = false
	r.lastCharNewln = true
	clear(r.toolStarts)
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
