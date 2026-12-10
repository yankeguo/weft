package channel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/tools"
)

// ApprovalDecision represents a human operator's decision for a pending tool approval.
type ApprovalDecision string

const (
	DecisionOnce    ApprovalDecision = "once"
	DecisionSession ApprovalDecision = "session"
	DecisionDeny    ApprovalDecision = "deny"
)

// ParseApprovalDecision normalizes decision strings from interactive buttons or REST calls.
func ParseApprovalDecision(raw string) (ApprovalDecision, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "once", "allow", "allow_once", "approve", "approve_once", "yes", "y":
		return DecisionOnce, nil
	case "session", "allow_session", "approve_session", "always", "a":
		return DecisionSession, nil
	case "deny", "reject", "no", "n":
		return DecisionDeny, nil
	default:
		return "", fmt.Errorf("invalid approval decision %q (expected once|session|deny)", raw)
	}
}

// PendingApproval describes an awaiting tool approval request.
type PendingApproval struct {
	ID          string
	SessionKey  string
	RequesterID string
	IsGroup     bool
	Request     tools.ApprovalRequest
	CreatedAt   time.Time

	ch   chan approvalOutcome
	done bool
}

type approvalOutcome struct {
	decision   ApprovalDecision
	operatorID string
}

// ApprovalBroker coordinates asynchronous human-in-the-loop tool approvals across
// channel callbacks (Feishu card buttons, WeCom template_card clicks, HTTP endpoints).
// When attached to a StateStore, sticky per-session approvals are persisted to
// ./data/channels/<name>/approvals.json so they survive container restarts.
type ApprovalBroker struct {
	mu             sync.Mutex
	pending        map[string]*PendingApproval
	sessionAllowed map[string]map[string]bool // sessionKey -> toolName -> allowed
	state          *StateStore
}

// NewApprovalBroker creates an empty ApprovalBroker.
func NewApprovalBroker() *ApprovalBroker {
	return &ApprovalBroker{
		pending:        make(map[string]*PendingApproval),
		sessionAllowed: make(map[string]map[string]bool),
	}
}

// AttachStateStore backs sticky per-session approvals with a persistent channel StateStore.
func (b *ApprovalBroker) AttachStateStore(st *StateStore) {
	b.mu.Lock()
	b.state = st
	b.mu.Unlock()
}

// IsSessionAllowed reports whether toolName has already been sticky-approved in sessionKey.
func (b *ApprovalBroker) IsSessionAllowed(sessionKey, toolName string) bool {
	b.mu.Lock()
	if b.sessionAllowed[sessionKey][toolName] {
		b.mu.Unlock()
		return true
	}
	st := b.state
	b.mu.Unlock()
	if st != nil {
		return st.IsToolApprovedInSession(sessionKey, toolName)
	}
	return false
}

// ClearSession removes sticky per-session tool approvals (e.g. on /new or /reset).
func (b *ApprovalBroker) ClearSession(sessionKey string) {
	b.mu.Lock()
	delete(b.sessionAllowed, sessionKey)
	st := b.state
	b.mu.Unlock()
	if st != nil {
		_ = st.ClearSessionApprovals(sessionKey)
	}
}

// Register creates a pending approval entry with a unique random ID.
func (b *ApprovalBroker) Register(sessionKey, requesterID string, isGroup bool, req tools.ApprovalRequest) *PendingApproval {
	id := generateApprovalID()
	p := &PendingApproval{
		ID:          id,
		SessionKey:  sessionKey,
		RequesterID: requesterID,
		IsGroup:     isGroup,
		Request:     req,
		CreatedAt:   time.Now().UTC(),
		ch:          make(chan approvalOutcome, 1),
	}
	b.mu.Lock()
	b.pending[id] = p
	b.mu.Unlock()
	return p
}

// Cancel removes a pending approval if still unresolved.
func (b *ApprovalBroker) Cancel(id string) {
	b.mu.Lock()
	if p, ok := b.pending[id]; ok {
		p.done = true
		delete(b.pending, id)
	}
	b.mu.Unlock()
}

// Resolve submits an operator decision for approvalID, validating operator authorization
// against cfg.AllowsApprover when cfg != nil and checkOperator is true.
func (b *ApprovalBroker) Resolve(id string, decision ApprovalDecision, operatorID string, cfg *config.ChannelConfig, checkOperator bool) (*PendingApproval, error) {
	b.mu.Lock()
	p, ok := b.pending[id]
	if !ok || p.done {
		b.mu.Unlock()
		return nil, fmt.Errorf("approval %q not found or already resolved", id)
	}
	if checkOperator && cfg != nil && !cfg.AllowsApprover(operatorID, p.RequesterID, p.IsGroup) {
		b.mu.Unlock()
		return nil, fmt.Errorf("operator %q is not authorized to resolve approval %q", operatorID, id)
	}
	p.done = true
	delete(b.pending, id)
	var persistState *StateStore
	if decision == DecisionSession {
		if b.sessionAllowed[p.SessionKey] == nil {
			b.sessionAllowed[p.SessionKey] = make(map[string]bool)
		}
		b.sessionAllowed[p.SessionKey][p.Request.ToolName] = true
		persistState = b.state
	}
	b.mu.Unlock()

	if persistState != nil {
		_ = persistState.RecordSessionApproval(p.SessionKey, p.Request.ToolName)
	}

	p.ch <- approvalOutcome{decision: decision, operatorID: operatorID}
	return p, nil
}

// Wait blocks until the pending approval is resolved, ctx is canceled, or timeout elapses.
func (b *ApprovalBroker) Wait(ctx context.Context, p *PendingApproval, timeout time.Duration) (ApprovalDecision, string, error) {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case out := <-p.ch:
		return out.decision, out.operatorID, nil
	case <-ctx.Done():
		b.Cancel(p.ID)
		return DecisionDeny, "", ctx.Err()
	case <-timer.C:
		b.Cancel(p.ID)
		return DecisionDeny, "", nil
	}
}

// BrokerApprover adapts an ApprovalBroker plus a channel-specific prompt sender into tools.Approver.
type BrokerApprover struct {
	Broker      *ApprovalBroker
	SessionKey  string
	RequesterID string
	IsGroup     bool
	Timeout     time.Duration
	SendPrompt  func(ctx context.Context, pending *PendingApproval) error
	OnTimeout   func(ctx context.Context, pending *PendingApproval)
}

// Approve implements tools.Approver.
func (a *BrokerApprover) Approve(ctx context.Context, req tools.ApprovalRequest) (bool, error) {
	if a.Broker == nil {
		return false, nil
	}
	if a.Broker.IsSessionAllowed(a.SessionKey, req.ToolName) {
		return true, nil
	}
	p := a.Broker.Register(a.SessionKey, a.RequesterID, a.IsGroup, req)
	if a.SendPrompt != nil {
		if err := a.SendPrompt(ctx, p); err != nil {
			a.Broker.Cancel(p.ID)
			return false, fmt.Errorf("send approval prompt: %w", err)
		}
	}
	decision, _, err := a.Broker.Wait(ctx, p, a.Timeout)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		return false, err
	}
	if decision == DecisionOnce || decision == DecisionSession {
		return true, nil
	}
	if a.OnTimeout != nil && decision == DecisionDeny {
		// OnTimeout is only relevant when unresolved, handled safely if needed.
	}
	return false, nil
}

func generateApprovalID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "apr_" + hex.EncodeToString(b[:])
}
