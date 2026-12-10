package tui

import (
	"strings"
	"sync"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
)

// MarkdownRenderer wraps Glamour with zero-margin styling, dark/light selection
// (without runtime OSC terminal queries), multi-width caching, and streaming fence closure.
type MarkdownRenderer struct {
	dark bool

	mu        sync.Mutex
	renderers map[int]*glamour.TermRenderer
}

// NewMarkdownRenderer creates a Markdown renderer using the given dark/light palette.
func NewMarkdownRenderer(dark bool) *MarkdownRenderer {
	return &MarkdownRenderer{
		dark:      dark,
		renderers: make(map[int]*glamour.TermRenderer, 4),
	}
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
	if m.renderers == nil {
		m.renderers = make(map[int]*glamour.TermRenderer, 4)
	}
	if r, ok := m.renderers[width]; ok && r != nil {
		return r, nil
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
	// Keep up to 6 cached widths so BlockSystem (width-2) and BlockAssistant (width)
	// never thrash each other without letting repeated terminal resizes grow unboundedly.
	if len(m.renderers) >= 6 {
		clear(m.renderers)
	}
	m.renderers[width] = r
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

// closeOpenCodeFence appends a matching closing fence if src has an unclosed backtick or tilde block.
// Supports arbitrary CommonMark fence lengths (3, 4, 5+ chars) so nested markdown examples stay balanced.
func closeOpenCodeFence(src string) string {
	var (
		openChar byte
		openLen  int
	)
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if len(trimmed) < 3 {
			continue
		}
		ch := trimmed[0]
		if ch != '`' && ch != '~' {
			continue
		}
		count := 0
		for count < len(trimmed) && trimmed[count] == ch {
			count++
		}
		if count < 3 {
			continue
		}
		rest := trimmed[count:]
		if openLen == 0 {
			// Backtick info strings may not contain backticks per CommonMark.
			if ch == '`' && strings.ContainsRune(rest, '`') {
				continue
			}
			openChar = ch
			openLen = count
		} else if ch == openChar && count >= openLen && strings.TrimSpace(rest) == "" {
			openChar = 0
			openLen = 0
		}
	}
	if openLen > 0 {
		if !strings.HasSuffix(src, "\n") {
			src += "\n"
		}
		src += strings.Repeat(string(openChar), openLen)
	}
	return src
}
