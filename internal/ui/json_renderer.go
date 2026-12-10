package ui

import (
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

// JSONRenderer emits newline-delimited JSON (NDJSON) events for programmatic integration.
type JSONRenderer struct {
	Out io.Writer

	mu         sync.Mutex
	toolStarts map[string]time.Time
}

func NewJSONRenderer(out io.Writer) *JSONRenderer {
	return &JSONRenderer{
		Out:        out,
		toolStarts: make(map[string]time.Time),
	}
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

// EmitSession emits an initial session metadata event so programmatic callers
// can capture the session_id, agent, and model for subsequent runs.
func (r *JSONRenderer) EmitSession(user, sessionID, agentName, modelName string) {
	r.emit(map[string]any{
		"type":       "session",
		"user":       user,
		"session_id": sessionID,
		"agent":      agentName,
		"model":      modelName,
	})
}

// EmitError emits a structured error event when a turn fails or is interrupted.
func (r *JSONRenderer) EmitError(err error) {
	if err == nil {
		return
	}
	r.emit(map[string]any{"type": "error", "error": err.Error()})
}

func (r *JSONRenderer) OnThinkingDelta(text string) {
	if text == "" {
		return
	}
	r.emit(map[string]any{"type": "thinking_delta", "text": text})
}

func (r *JSONRenderer) OnTextDelta(text string) {
	if text == "" {
		return
	}
	r.emit(map[string]any{"type": "text_delta", "text": text})
}

func (r *JSONRenderer) OnToolCallStart(id, name, summary string) {
	r.mu.Lock()
	if r.toolStarts == nil {
		r.toolStarts = make(map[string]time.Time)
	}
	r.toolStarts[id] = time.Now()
	r.mu.Unlock()
	r.emit(map[string]any{"type": "tool_start", "id": id, "name": name, "summary": summary})
}

func (r *JSONRenderer) OnToolCallResult(id, name string, res tools.Result) {
	var durMs int64
	r.mu.Lock()
	if started, ok := r.toolStarts[id]; ok {
		durMs = time.Since(started).Milliseconds()
		delete(r.toolStarts, id)
	}
	r.mu.Unlock()
	ev := map[string]any{
		"type":     "tool_result",
		"id":       id,
		"name":     name,
		"is_error": res.IsError,
		"summary":  tools.SummarizeParts(res.Parts, 140),
	}
	if durMs > 0 {
		ev["duration_ms"] = durMs
	}
	r.emit(ev)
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
