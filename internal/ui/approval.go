package ui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/yankeguo/weft/internal/tools"
)

// TerminalApprover prompts the user in the terminal before running mutating tools.
type TerminalApprover struct {
	In    io.Reader
	Out   io.Writer
	Color bool

	mu            sync.Mutex
	alwaysAllowed map[string]bool
}

// NewTerminalApprover creates an interactive terminal approval handler.
func NewTerminalApprover(in io.Reader, out io.Writer) *TerminalApprover {
	return &TerminalApprover{
		In:            in,
		Out:           out,
		Color:         shouldUseColor(out),
		alwaysAllowed: make(map[string]bool),
	}
}

func (a *TerminalApprover) Approve(ctx context.Context, req tools.ApprovalRequest) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.alwaysAllowed[req.ToolName] {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	header := fmt.Sprintf("[Approve %s] %s", req.ToolName, req.Summary)
	if a.Color {
		colorCode := ansiYellow + ansiBold
		if req.ToolName == "bash" {
			colorCode = ansiRed + ansiBold
		}
		header = colorCode + header + ansiReset
	}
	fmt.Fprintln(a.Out, header)
	if strings.TrimSpace(req.Detail) != "" && req.Detail != req.Summary {
		fmt.Fprintln(a.Out, req.Detail)
	}
	fmt.Fprintf(a.Out, "Allow %s? [y]es / [n]o / [a]lways for session: ", req.ToolName)

	line, err := ReadLineUnbuffered(a.In)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, nil
	}

	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	case "a", "always":
		a.alwaysAllowed[req.ToolName] = true
		return true, nil
	default:
		return false, nil
	}
}

// ReadLineUnbuffered reads one line byte-by-byte without read-ahead buffering
// so stdin can be safely shared across interactive prompts and scanners.
func ReadLineUnbuffered(r io.Reader) (string, error) {
	var buf []byte
	var b [1]byte
	for {
		n, err := r.Read(b[:])
		if n > 0 {
			if b[0] == '\n' {
				return strings.TrimRight(string(buf), "\r"), nil
			}
			buf = append(buf, b[0])
		}
		if err != nil {
			if len(buf) > 0 {
				return strings.TrimRight(string(buf), "\r"), nil
			}
			return "", err
		}
	}
}
