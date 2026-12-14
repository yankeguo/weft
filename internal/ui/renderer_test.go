package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/tools"
)

func TestTerminalRendererSeparatesPreAndPostToolStdout(t *testing.T) {
	var out, status bytes.Buffer
	r := NewTerminalRenderer(&out, &status, true)

	r.OnTextDelta("Checking file.")
	r.OnToolCallStart("c1", "read_file", "read_file a.txt")
	r.OnToolCallResult("c1", "read_file", tools.TextResult("ok"))
	r.OnTextDelta("Done!")
	r.OnUsage(llm.Usage{InputTokens: 100, OutputTokens: 20, ThinkingTokens: 12, CacheReadTokens: 64, CacheWriteTokens: 16})
	r.OnTurnEnd("stop")

	wantOut := "Checking file.\n\nDone!\n"
	if out.String() != wantOut {
		t.Fatalf("stdout = %q, want %q", out.String(), wantOut)
	}
	if !strings.Contains(status.String(), "thinking=12") || !strings.Contains(status.String(), "cache_read=64") || !strings.Contains(status.String(), "cache_write=16") {
		t.Fatalf("unexpected status output:\n%s", status.String())
	}
}

func TestTerminalRendererThinkingSubagentsErrorAndReset(t *testing.T) {
	var buf bytes.Buffer
	r := NewTerminalRenderer(&buf, &buf, true)
	r.Color = true

	r.OnThinkingDelta("step 1")
	r.OnThinkingDelta(" step 2")
	r.OnSubagentStart("worker", "analyze\nlogs", 1)
	r.OnSubagentStart("worker", "nested task", 2)
	r.OnSubagentEnd("worker", nil)
	r.OnSubagentEnd("worker", errors.New("boom"))
	r.OnToolCallStart("t1", "bash", "bash ls")
	r.OnToolCallResult("t1", "bash", tools.ErrorResult("exit 1"))
	r.OnTextDelta("All set.")
	r.OnUsage(llm.Usage{InputTokens: 10, OutputTokens: 5})
	r.OnTurnEnd("stop")

	got := buf.String()
	for _, want := range []string{"thinking:", "step 1 step 2", "subagent[1] worker:", "subagent[2] worker:", "finished", "failed: boom", "exit 1", "All set.", "in=10 out=5"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in terminal output:\n%s", want, got)
		}
	}

	// Reset mid-thinking must close ANSI style cleanly.
	buf.Reset()
	r.OnThinkingDelta("interrupted thought")
	r.Reset()
	if !strings.Contains(buf.String(), ansiReset) {
		t.Fatalf("expected Reset() to close thinking ANSI style, got %q", buf.String())
	}
}

func TestJSONRendererAllEvents(t *testing.T) {
	var buf bytes.Buffer
	r := NewJSONRenderer(&buf)
	r.EmitSession("alice", "sess-1", "default", "gpt-5")
	r.OnThinkingDelta("plan")
	r.OnTextDelta("hello")
	r.OnToolCallStart("call-1", "read_file", "read_file foo.txt")
	r.OnToolCallResult("call-1", "read_file", tools.TextResult("file content"))
	r.OnSubagentStart("helper", "check", 1)
	r.OnSubagentEnd("helper", errors.New("timeout"))
	r.OnUsage(llm.Usage{InputTokens: 50, OutputTokens: 10})
	r.OnTurnEnd("stop")
	r.EmitError(errors.New("interrupted"))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 10 {
		t.Fatalf("expected 10 NDJSON lines, got %d:\n%s", len(lines), buf.String())
	}
	wantTypes := []string{"session", "thinking_delta", "text_delta", "tool_start", "tool_result", "subagent_start", "subagent_end", "usage", "turn_end", "error"}
	for i, line := range lines {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
		if ev["type"] != wantTypes[i] {
			t.Fatalf("line %d type = %v, want %q", i, ev["type"], wantTypes[i])
		}
	}
}

func TestTerminalApproverDecisionsAndContextCancel(t *testing.T) {
	var out bytes.Buffer
	approver := NewTerminalApprover(strings.NewReader("y\nn\na\n"), &out)
	approver.Color = true

	ok, err := approver.Approve(context.Background(), tools.ApprovalRequest{ToolName: "write_file", Summary: "write a.txt", Detail: "content"})
	if err != nil || !ok {
		t.Fatalf("expected allow once on 'y', ok=%v err=%v", ok, err)
	}
	ok, err = approver.Approve(context.Background(), tools.ApprovalRequest{ToolName: "bash", Summary: "rm -rf tmp"})
	if err != nil || ok {
		t.Fatalf("expected deny on 'n', ok=%v err=%v", ok, err)
	}
	ok, err = approver.Approve(context.Background(), tools.ApprovalRequest{ToolName: "edit_file", Summary: "edit a.txt"})
	if err != nil || !ok {
		t.Fatalf("expected allow always on 'a', ok=%v err=%v", ok, err)
	}
	// Sticky always-allow should not consume stdin or re-prompt.
	beforeLen := out.Len()
	ok, err = approver.Approve(context.Background(), tools.ApprovalRequest{ToolName: "edit_file", Summary: "edit b.txt"})
	if err != nil || !ok || out.Len() != beforeLen {
		t.Fatalf("expected sticky always-allow without re-prompt, ok=%v err=%v", ok, err)
	}

	// Pre-canceled context returns context.Canceled immediately.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ok, err := approver.Approve(cctx, tools.ApprovalRequest{ToolName: "bash", Summary: "echo hi"}); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("expected context.Canceled on pre-canceled ctx, ok=%v err=%v", ok, err)
	}

	// Pollable OS pipe unblocks promptly when context is canceled mid-prompt.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()
	defer pw.Close()

	pipeApprover := NewTerminalApprover(pr, &out)
	waitCtx, cancelWait := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancelWait()
	}()
	done := make(chan error, 1)
	go func() {
		_, aerr := pipeApprover.Approve(waitCtx, tools.ApprovalRequest{ToolName: "bash", Summary: "sleep 1"})
		done <- aerr
	}()
	select {
	case aerr := <-done:
		if !errors.Is(aerr, context.Canceled) {
			t.Fatalf("expected context.Canceled from pipe approver, got %v", aerr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TerminalApprover.Approve did not unblock on context cancellation")
	}

	// OneShot mode rejects 'a' (never sticky) and accepts 'y' without caching.
	var oneShotOut bytes.Buffer
	oneShotApprover := NewTerminalApprover(strings.NewReader("a\ny\nn\n"), &oneShotOut)
	if ok, err := oneShotApprover.Approve(context.Background(), tools.ApprovalRequest{ToolName: "request_approval", Summary: "Deploy", OneShot: true}); err != nil || ok {
		t.Fatalf("expected OneShot to reject 'a', got ok=%v err=%v", ok, err)
	}
	if ok, err := oneShotApprover.Approve(context.Background(), tools.ApprovalRequest{ToolName: "request_approval", Summary: "Deploy", OneShot: true}); err != nil || !ok {
		t.Fatalf("expected OneShot to accept 'y', got ok=%v err=%v", ok, err)
	}
	if ok, err := oneShotApprover.Approve(context.Background(), tools.ApprovalRequest{ToolName: "request_approval", Summary: "Deploy", OneShot: true}); err != nil || ok {
		t.Fatalf("expected OneShot second call to prompt again and deny 'n', got ok=%v err=%v", ok, err)
	}
	if strings.Contains(oneShotOut.String(), "[a]lways") {
		t.Fatalf("OneShot prompt should not offer [a]lways:\n%s", oneShotOut.String())
	}
}
