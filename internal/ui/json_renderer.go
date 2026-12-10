package ui

import (
	"encoding/json"
	"io"
	"sync"

	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

// JSONRenderer emits newline-delimited JSON (NDJSON) events for programmatic integration.
type JSONRenderer struct {
	Out io.Writer
	mu  sync.Mutex
}

func NewJSONRenderer(out io.Writer) *JSONRenderer {
	return &JSONRenderer{Out: out}
}

func (r *JSONRenderer) emit(v any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = r.Out.Write(append(b, '\n'))
}

func (r *JSONRenderer) OnThinkingDelta(text string) {
	r.emit(map[string]any{"type": "thinking_delta", "text": text})
}

func (r *JSONRenderer) OnTextDelta(text string) {
	r.emit(map[string]any{"type": "text_delta", "text": text})
}

func (r *JSONRenderer) OnToolCallStart(id, name, summary string) {
	r.emit(map[string]any{"type": "tool_start", "id": id, "name": name, "summary": summary})
}

func (r *JSONRenderer) OnToolCallResult(id, name string, res tools.Result) {
	r.emit(map[string]any{
		"type":     "tool_result",
		"id":       id,
		"name":     name,
		"is_error": res.IsError,
		"summary":  tools.SummarizeParts(res.Parts, 140),
	})
}

func (r *JSONRenderer) OnSubagentStart(targetAgent, task string, depth int) {
	r.emit(map[string]any{"type": "subagent_start", "agent": targetAgent, "task": task, "depth": depth})
}

func (r *JSONRenderer) OnSubagentEnd(targetAgent string, err error) {
	ev := map[string]any{"type": "subagent_end", "agent": targetAgent}
	if err != nil {
		ev["error"] = err.Error()
	}
	r.emit(ev)
}

func (r *JSONRenderer) OnUsage(usage llm.Usage) {
	r.emit(map[string]any{"type": "usage", "usage": usage})
}

func (r *JSONRenderer) OnTurnEnd(stopReason string) {
	r.emit(map[string]any{"type": "turn_end", "stop_reason": stopReason})
}
