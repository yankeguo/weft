package ui

import (
	"bytes"
	"strings"
	"testing"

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
