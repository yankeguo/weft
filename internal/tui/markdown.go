package tui

import (
	"strings"
	"sync"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
)

// MarkdownRenderer wraps Glamour with zero-margin styling, dark/light selection
// (without runtime OSC terminal queries), width caching, and streaming fence closure.
type MarkdownRenderer struct {
	dark bool

	mu       sync.Mutex
	width    int
	renderer *glamour.TermRenderer
}

// NewMarkdownRenderer creates a Markdown renderer using the given dark/light palette.
func NewMarkdownRenderer(dark bool) *MarkdownRenderer {
	return &MarkdownRenderer{dark: dark}
}

// Render converts Markdown source into styled terminal ANSI wrapped cleanly to width.
func (m *MarkdownRenderer) Render(src string, width int) string {
	trimmed := strings.TrimSpace(src)
	if trimmed == "" {
		return ""
	}
	if width < 24 {
		width = 24
	}
	// Close any in-flight unclosed fenced code block so streaming code gets live highlighting.
	prepared := closeOpenCodeFence(src)

	r, err := m.getRenderer(width)
	if err != nil {
		return strings.TrimRight(src, "\n")
	}
	out, err := r.Render(prepared)
	if err != nil {
		return strings.TrimRight(src, "\n")
	}
	return strings.Trim(out, "\n")
}

func (m *MarkdownRenderer) getRenderer(width int) (*glamour.TermRenderer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.renderer != nil && m.width == width {
		return m.renderer, nil
	}

	styleCfg := buildMarkdownStyle(m.dark)
	r, err := glamour.NewTermRenderer(
		glamour.WithStyles(styleCfg),
		glamour.WithWordWrap(width),
		glamour.WithPreservedNewLines(),
	)
	if err != nil {
		return nil, err
	}
	m.width = width
	m.renderer = r
	return r, nil
}

func buildMarkdownStyle(dark bool) ansi.StyleConfig {
	var cfg ansi.StyleConfig
	if dark {
		cfg = styles.TokyoNightStyleConfig
	} else {
		cfg = styles.LightStyleConfig
	}
	// Strip outer Glamour document margins/blank lines so the TUI viewport controls layout cleanly.
	zero := uint(0)
	cfg.Document.Margin = &zero
	cfg.Document.BlockPrefix = ""
	cfg.Document.BlockSuffix = ""

	one := uint(1)
	cfg.CodeBlock.Margin = &one
	return cfg
}

// closeOpenCodeFence appends a matching closing fence if src has an unclosed ``` or ~~~ block.
func closeOpenCodeFence(src string) string {
	var openFence string
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if openFence == "" {
			if strings.HasPrefix(trimmed, "```") {
				openFence = "```"
			} else if strings.HasPrefix(trimmed, "~~~") {
				openFence = "~~~"
			}
		} else {
			if strings.HasPrefix(trimmed, openFence) && strings.TrimSpace(trimmed[len(openFence):]) == "" {
				openFence = ""
			}
		}
	}
	if openFence != "" {
		if !strings.HasSuffix(src, "\n") {
			src += "\n"
		}
		src += openFence
	}
	return src
}
