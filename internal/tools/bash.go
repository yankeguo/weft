package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/yankeguo/weft/internal/sandbox"
)

const (
	defaultBashTimeoutSec = 60
	maxBashTimeoutSec     = 600
	maxBashOutputBytes    = 32 * 1024
)

// BashTool executes shell commands inside the working directory with process-group cleanup.
type BashTool struct{}

func (t *BashTool) Name() string { return "bash" }
func (t *BashTool) Description() string {
	return "Execute a POSIX shell command using /bin/sh -c and return combined stdout/stderr and exit code."
}
func (t *BashTool) Mutating() bool { return true }
func (t *BashTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "command": { "type": "string", "description": "Shell command to execute." },
    "workdir": { "type": "string", "description": "Optional working directory override." },
    "timeout_seconds": { "type": "integer", "description": "Command timeout in seconds (default 60, max 600)." }
  },
  "required": ["command"]
}`)
}

func (t *BashTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Command string `json:"command"`
		WorkDir string `json:"workdir"`
	}
	_ = json.Unmarshal(args, &in)
	if in.WorkDir != "" {
		return fmt.Sprintf("bash (in %s): %s", in.WorkDir, truncatePreview(in.Command, 120)), in.Command
	}
	return fmt.Sprintf("bash: %s", truncatePreview(in.Command, 120)), in.Command
}

func (t *BashTool) Execute(ctx context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Command        string `json:"command"`
		WorkDir        string `json:"workdir"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if strings.TrimSpace(in.Command) == "" {
		return ErrorResult("command is required"), nil
	}

	workDir := ectx.WorkDir
	if ectx.Sandbox != nil {
		var err error
		workDir, err = ectx.Sandbox.ResolveWorkDir(in.WorkDir)
		if err != nil {
			return ErrorResult(err.Error()), nil
		}
	} else if strings.TrimSpace(in.WorkDir) != "" {
		var err error
		workDir, err = ectx.ResolvePath("exec", in.WorkDir)
		if err != nil {
			return ErrorResult(err.Error()), nil
		}
	}

	timeoutSec := in.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = defaultBashTimeoutSec
	}
	if timeoutSec > maxBashTimeoutSec {
		timeoutSec = maxBashTimeoutSec
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	shellCmd := sandbox.WrapShellCommand(in.Command, ectx.Isolation)
	cmd := exec.CommandContext(runCtx, "/bin/sh", "-c", shellCmd)
	sandbox.ConfigureCmd(cmd, ectx.Isolation, workDir)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	// Ensure detached/setsid grandchildren holding stdout/stderr open cannot hang Wait() forever.
	cmd.WaitDelay = 2 * time.Second

	output := newHeadTailBuffer(maxBashOutputBytes)
	cmd.Stdout = output
	cmd.Stderr = output

	if err := cmd.Start(); err != nil {
		return ErrorResult(fmt.Sprintf("failed to start command: %v", err)), nil
	}

	waitErr := cmd.Wait()
	text := sanitizeBashOutput(output.String())

	// Check parent cancellation/deadline BEFORE tool-local timeout so caller interruption
	// is never misattributed to the per-command timeout.
	if ctx.Err() != nil {
		return ErrorResult("[command interrupted]"), ctx.Err()
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		if text != "" {
			text += "\n"
		}
		text += fmt.Sprintf("[command timed out after %ds and process group was terminated]", timeoutSec)
		return ErrorResult(text), nil
	}

	exitCode := 0
	var killedSig syscall.Signal
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
			if ws, ok := exitErr.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				killedSig = ws.Signal()
			}
		} else if errors.Is(waitErr, exec.ErrWaitDelay) {
			// Command exited cleanly, but a detached background child kept stdout/stderr open.
			if text != "" {
				text += "\n"
			}
			text += "[note: background child held output pipes open after command exited]"
		} else {
			return ErrorResult(fmt.Sprintf("command error: %v\n%s", waitErr, text)), nil
		}
	}

	if killedSig != 0 {
		marker := fmt.Sprintf("[killed by signal: %s]", killedSig.String())
		if text == "" {
			text = "(no output)\n" + marker
		} else {
			text = strings.TrimRight(text, "\n") + "\n" + marker
		}
		return ErrorResult(text), nil
	}

	if exitCode != 0 {
		if text == "" {
			text = fmt.Sprintf("(no output)\n[exit code: %d]", exitCode)
		} else {
			text = fmt.Sprintf("%s\n[exit code: %d]", strings.TrimRight(text, "\n"), exitCode)
		}
		return ErrorResult(text), nil
	}
	if text == "" {
		text = "(no output)"
	}
	return TextResult(text), nil
}

func sanitizeBashOutput(s string) string {
	if !strings.ContainsRune(s, 0) {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

// headTailBuffer captures up to maxBytes of output in constant memory,
// preserving the first half and a rolling tail of the last half when exceeded.
type headTailBuffer struct {
	mu       sync.Mutex
	maxBytes int
	half     int
	head     []byte
	tail     []byte
	tailPos  int
	tailFull bool
	total    int64
}

func newHeadTailBuffer(maxBytes int) *headTailBuffer {
	half := maxBytes / 2
	if half < 1 {
		half = 1
	}
	return &headTailBuffer{
		maxBytes: maxBytes,
		half:     half,
		head:     make([]byte, 0, min(maxBytes, 4096)),
	}
}

func (b *headTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	origLen := len(p)
	b.total += int64(origLen)

	// Fill head up to maxBytes initially so non-overflowing output stays contiguous.
	if len(b.tail) == 0 && len(b.head)+len(p) <= b.maxBytes {
		b.head = append(b.head, p...)
		return origLen, nil
	}

	// Transition from contiguous buffer to head + rolling tail ring.
	if len(b.tail) == 0 {
		b.tail = make([]byte, b.half)
		overflow := b.head[min(len(b.head), b.half):]
		b.head = append([]byte(nil), b.head[:min(len(b.head), b.half)]...)
		b.writeTail(overflow)
	}
	// Top up head if it wasn't completely full yet (only possible if len(p) > maxBytes on first write).
	if len(b.head) < b.half {
		need := b.half - len(b.head)
		take := min(need, len(p))
		b.head = append(b.head, p[:take]...)
		p = p[take:]
	}
	if len(p) > 0 {
		b.writeTail(p)
	}
	return origLen, nil
}

func (b *headTailBuffer) writeTail(p []byte) {
	if len(p) >= len(b.tail) {
		copy(b.tail, p[len(p)-len(b.tail):])
		b.tailPos = 0
		b.tailFull = true
		return
	}
	n := copy(b.tail[b.tailPos:], p)
	b.tailPos += n
	if b.tailPos == len(b.tail) {
		b.tailPos = 0
		b.tailFull = true
	}
	if n < len(p) {
		rem := p[n:]
		copy(b.tail, rem)
		b.tailPos = len(rem)
	}
}

func (b *headTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.tail) == 0 {
		return string(b.head)
	}
	var tailBytes []byte
	if b.tailFull {
		tailBytes = make([]byte, len(b.tail))
		first := copy(tailBytes, b.tail[b.tailPos:])
		copy(tailBytes[first:], b.tail[:b.tailPos])
	} else {
		tailBytes = b.tail[:b.tailPos]
	}
	headStr := trimTrailingInvalidUTF8(b.head)
	tailStr := trimLeadingInvalidUTF8(tailBytes)
	omitted := b.total - int64(len(headStr)) - int64(len(tailStr))
	if omitted < 0 {
		omitted = 0
	}
	return headStr + fmt.Sprintf("\n... [%d bytes omitted] ...\n", omitted) + tailStr
}

func trimTrailingInvalidUTF8(b []byte) string {
	for range 3 {
		if len(b) == 0 {
			break
		}
		if r, size := utf8.DecodeLastRune(b); r == utf8.RuneError && size == 1 {
			b = b[:len(b)-1]
			continue
		}
		break
	}
	return string(b)
}

func trimLeadingInvalidUTF8(b []byte) string {
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return string(b)
}
