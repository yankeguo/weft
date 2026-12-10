package channel

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// StreamBuffer encapsulates the thread-safe streaming state machine shared by IM
// channel responders (Feishu CardKit/PATCH, WeCom AI Bot streaming).
// It tracks streamed assistant text, thinking length, active tool/subagent status,
// throttle timestamps, and finalization state.
type StreamBuffer struct {
	mu          sync.Mutex
	buf         strings.Builder
	activeTool  string
	thinkingLen int
	needStepSep bool
	lastFlush   time.Time
	finished    bool
}

// NewStreamBuffer creates an initialized StreamBuffer with lastFlush set to now.
func NewStreamBuffer() *StreamBuffer {
	return &StreamBuffer{lastFlush: time.Now()}
}

// OnThinkingDelta records thinking progress and reports whether a throttled flush
// should be triggered (only while no visible assistant text has arrived yet).
func (b *StreamBuffer) OnThinkingDelta(text string, minGap time.Duration) bool {
	if text == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished {
		return false
	}
	b.thinkingLen += utf8.RuneCountInString(text)
	return b.buf.Len() == 0 && time.Since(b.lastFlush) >= minGap
}

// OnTextDelta appends streamed assistant text and reports whether a throttled flush
// should be triggered.
func (b *StreamBuffer) OnTextDelta(text string, minGap time.Duration) bool {
	if text == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished {
		return false
	}
	if b.needStepSep {
		b.needStepSep = false
		if b.buf.Len() > 0 && !strings.HasSuffix(b.buf.String(), "\n") && !strings.HasPrefix(text, "\n") {
			b.buf.WriteString("\n\n")
		}
	}
	b.buf.WriteString(text)
	return time.Since(b.lastFlush) >= minGap
}

// OnToolCallStart records a sanitized single-line tool execution indicator.
func (b *StreamBuffer) OnToolCallStart(summary string) {
	b.mu.Lock()
	if !b.finished {
		b.activeTool = sanitizeToolStatus(summary)
	}
	b.mu.Unlock()
}

// OnToolCallResult clears the active tool indicator and marks that subsequent text
// belongs to a new assistant step.
func (b *StreamBuffer) OnToolCallResult() {
	b.mu.Lock()
	b.activeTool = ""
	if b.buf.Len() > 0 {
		b.needStepSep = true
	}
	b.mu.Unlock()
}

// OnSubagentStart records a sanitized subagent delegation indicator.
func (b *StreamBuffer) OnSubagentStart(targetAgent string) {
	b.OnToolCallStart("delegate_agent " + targetAgent)
}

// OnSubagentEnd clears the active subagent indicator.
func (b *StreamBuffer) OnSubagentEnd() {
	b.OnToolCallResult()
}

// BeginFlush checks finished/throttle state atomically and, when eligible, updates
// lastFlush and returns the rendered Markdown snapshot to transmit.
func (b *StreamBuffer) BeginFlush(force bool, minGap time.Duration) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished {
		return "", false
	}
	if !force && minGap > 0 && time.Since(b.lastFlush) < minGap {
		return "", false
	}
	b.lastFlush = time.Now()
	return b.renderLocked(), true
}

// RenderMarkdown returns the current Markdown snapshot without updating lastFlush.
func (b *StreamBuffer) RenderMarkdown() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.renderLocked()
}

func (b *StreamBuffer) renderLocked() string {
	body := b.buf.String()
	if b.activeTool != "" {
		status := fmt.Sprintf("\n\n> ⏳ 正在执行: %s", formatInlineCode(b.activeTool))
		if body == "" {
			return strings.TrimSpace(status)
		}
		return body + status
	}
	if body == "" {
		if b.thinkingLen > 0 {
			return fmt.Sprintf("💭 思考中（已生成 %d 字）…", b.thinkingLen)
		}
		return "思考中…"
	}
	return body
}

// MarkFinished seals the buffer against further streaming flushes and returns finalText
// (falling back to any accumulated streamed text when finalText is empty).
func (b *StreamBuffer) MarkFinished(finalText string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.finished = true
	if finalText == "" {
		finalText = b.buf.String()
	}
	return finalText
}

// IsFinished reports whether MarkFinished has been called.
func (b *StreamBuffer) IsFinished() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.finished
}

// FormatFinalText formats the final IM reply text, appending a user-friendly
// interruption notice when turnErr is non-nil and returning a placeholder if empty.
func FormatFinalText(finalText string, turnErr error) string {
	rendered := strings.TrimSpace(finalText)
	if turnErr != nil {
		if rendered != "" {
			rendered += "\n\n"
		}
		rendered += fmt.Sprintf("⚠️ **执行中断**: %s", FormatUserError(turnErr))
	}
	if rendered == "" {
		return "（无文本输出）"
	}
	return rendered
}

// FormatUserError translates internal errors into concise, user-facing text
// without exposing raw Go context strings or host filesystem paths.
func FormatUserError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "已取消本次生成"
	case errors.Is(err, context.DeadlineExceeded):
		return "请求超时，请稍后重试"
	case errors.Is(err, ErrApprovalTimeout):
		return "审批已超时，操作未执行"
	case errors.Is(err, ErrAccessDenied):
		return "无权访问当前频道"
	default:
		msg := strings.TrimSpace(err.Error())
		if msg == "" {
			return "执行失败"
		}
		return msg
	}
}

func sanitizeToolStatus(summary string) string {
	s := strings.ReplaceAll(summary, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) > 120 {
		s = string(runes[:117]) + "..."
	}
	return s
}

func formatInlineCode(s string) string {
	if !strings.ContainsRune(s, '`') {
		return "`" + s + "`"
	}
	// Use a fence longer than any consecutive backtick run in s (CommonMark rule).
	maxRun, cur := 0, 0
	for _, r := range s {
		if r == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}
