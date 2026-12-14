package tui

import (
	"context"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/yankeguo/weft/internal/tools"
)

type approvalDecision int

const (
	decisionDeny approvalDecision = iota
	decisionAllowOnce
	decisionAllowAlways
)

type approvalRequestMsg struct {
	req   tools.ApprovalRequest
	reply chan approvalDecision
}

// ChannelApprover bridges tools.Approver into a running Bubble Tea program
// so mutating tool confirmations render as inline cards without stdin contention.
type ChannelApprover struct {
	program *tea.Program

	mu            sync.Mutex
	alwaysAllowed map[string]bool
}

// NewChannelApprover creates an approver wired to program.
func NewChannelApprover(program *tea.Program) *ChannelApprover {
	return &ChannelApprover{
		program:       program,
		alwaysAllowed: make(map[string]bool),
	}
}

func (a *ChannelApprover) Approve(ctx context.Context, req tools.ApprovalRequest) (bool, error) {
	if !req.OneShot {
		a.mu.Lock()
		if a.alwaysAllowed[req.ToolName] {
			a.mu.Unlock()
			return true, nil
		}
		a.mu.Unlock()
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}
	if a.program == nil {
		return false, nil
	}

	replyCh := make(chan approvalDecision, 1)
	a.program.Send(approvalRequestMsg{
		req:   req,
		reply: replyCh,
	})

	select {
	case dec := <-replyCh:
		switch dec {
		case decisionAllowAlways:
			if !req.OneShot {
				a.mu.Lock()
				a.alwaysAllowed[req.ToolName] = true
				a.mu.Unlock()
			}
			return true, nil
		case decisionAllowOnce:
			return true, nil
		default:
			return false, nil
		}
	case <-ctx.Done():
		return false, ctx.Err()
	}
}
