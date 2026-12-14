package ui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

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

	if !req.OneShot && a.alwaysAllowed[req.ToolName] {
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
	if req.OneShot {
		fmt.Fprintf(a.Out, "Approve %s? [y]es / [n]o: ", req.ToolName)
	} else {
		fmt.Fprintf(a.Out, "Allow %s? [y]es / [n]o / [a]lways for session: ", req.ToolName)
	}

	line, err := ReadLineUnbufferedContext(ctx, a.In)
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
		if req.OneShot {
			return false, nil
		}
		a.alwaysAllowed[req.ToolName] = true
		return true, nil
	default:
		return false, nil
	}
}

type readDeadliner interface {
	SetReadDeadline(time.Time) error
}

// ReadLineUnbufferedContext reads one line byte-by-byte without read-ahead buffering
// while interrupting pollable readers (such as OS pipes) cleanly when ctx is canceled.
func ReadLineUnbufferedContext(ctx context.Context, r io.Reader) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if d, ok := r.(readDeadliner); ok {
			stop := context.AfterFunc(ctx, func() {
				_ = d.SetReadDeadline(time.Now())
			})
			defer func() {
				stop()
				_ = d.SetReadDeadline(time.Time{})
			}()
		}
	}
	line, err := ReadLineUnbuffered(r)
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	return line, err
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
