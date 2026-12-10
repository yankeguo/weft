package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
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
	return "Execute a shell command using /bin/sh -c and return combined stdout/stderr and exit code."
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
	if strings.TrimSpace(in.WorkDir) != "" {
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

	cmd := exec.Command("/bin/sh", "-c", in.Command)
	cmd.Dir = workDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output

	if err := cmd.Start(); err != nil {
		return ErrorResult(fmt.Sprintf("failed to start command: %v", err)), nil
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-doneCh:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		waitErr = <-doneCh
	}

	text := truncateHeadTail(output.String(), maxBashOutputBytes)
	if timedOut {
		if text != "" {
			text += "\n"
		}
		text += fmt.Sprintf("[command timed out after %ds and process group was terminated]", timeoutSec)
		return ErrorResult(text), nil
	}
	if ctx.Err() != nil {
		return ErrorResult("[command interrupted]"), ctx.Err()
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return ErrorResult(fmt.Sprintf("command error: %v\n%s", waitErr, text)), nil
		}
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

func truncateHeadTail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	half := maxBytes / 2
	omitted := len(s) - maxBytes
	return s[:half] + fmt.Sprintf("\n... [%d bytes omitted] ...\n", omitted) + s[len(s)-half:]
}
