package channel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/tools"
)

// Sentinel errors returned by ApprovalBroker and BrokerApprover so channel drivers
// can map outcomes cleanly (e.g. HTTP 404 vs 403, or updating timed-out cards).
var (
	ErrApprovalNotFound     = errors.New("approval not found or already resolved")
	ErrUnauthorizedApprover = errors.New("operator is not authorized to resolve approval")
	ErrApprovalTimeout      = tools.ErrApprovalTimeout
)

// ApprovalDecision represents a human operator's decision for a pending tool approval.
type ApprovalDecision string

const (
	DecisionOnce    ApprovalDecision = "once"
	DecisionSession ApprovalDecision = "session"
	DecisionDeny    ApprovalDecision = "deny"
)

// Label returns a concise, user-facing status label for interactive IM tool approval cards.
func (d ApprovalDecision) Label() string {
	switch d {
	case DecisionOnce:
		return "✅ 已批准（本次）"
	case DecisionSession:
		return "✅ 已批准（本会话始终允许）"
	case DecisionDeny:
		return "❌ 已拒绝"
	default:
		return string(d)
	}
}

// UserApprovalLabel returns a concise status label for explicit sensitive-operation approval cards
// triggered by an agent's request_approval tool.
func (d ApprovalDecision) UserApprovalLabel() string {
	switch d {
	case DecisionOnce, DecisionSession:
		return "✅ 已批准"
	case DecisionDeny:
		return "❌ 已拒绝"
	default:
		return string(d)
	}
}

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

// PendingApprovalKind distinguishes automatic mutating-tool approvals from explicit
// agent-initiated approval_users requests sent as separate interactive cards.
type PendingApprovalKind string

const (
	ApprovalKindTool  PendingApprovalKind = "tool"
	ApprovalKindAgent PendingApprovalKind = "agent"
)

// PendingApproval describes an awaiting approval request.
type PendingApproval struct {
	ID               string
	Kind             PendingApprovalKind // "" / "tool" | "agent"
	RunID            string
	SessionKey       string
	RequesterID      string
	IsGroup          bool
	AllowedApprovers []string // Non-nil enforces explicit per-request approver list (agent approval_users)
	AgentName        string   // Set for ApprovalKindAgent
	Title            string   // Set for ApprovalKindAgent
	Reason           string   // Set for ApprovalKindAgent
	Details          string   // Set for ApprovalKindAgent
	Request          tools.ApprovalRequest
	CreatedAt        time.Time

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
// Persistence is serialized under b.mu so concurrent Resolve(DecisionSession) cannot
// resurrect cleared approvals in approvals.json out of order.
func (b *ApprovalBroker) ClearSession(sessionKey string) {
	b.mu.Lock()
	delete(b.sessionAllowed, sessionKey)
	if b.state != nil {
		_ = b.state.ClearSessionApprovals(sessionKey)
	}
	b.mu.Unlock()
}

// Register creates a pending approval entry with a unique random ID.
func (b *ApprovalBroker) Register(sessionKey, requesterID string, isGroup bool, req tools.ApprovalRequest) *PendingApproval {
	return b.RegisterWithRun("", sessionKey, requesterID, isGroup, req)
}

// RegisterWithRun creates a pending tool approval entry bound to runID with a unique random ID.
func (b *ApprovalBroker) RegisterWithRun(runID, sessionKey, requesterID string, isGroup bool, req tools.ApprovalRequest) *PendingApproval {
	id := generateApprovalID()
	p := &PendingApproval{
		ID:          id,
		Kind:        ApprovalKindTool,
		RunID:       runID,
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

// RegisterUserApproval creates a pending explicit sensitive-operation approval entry bound
// to the agent's configured approval_users list. AllowedApprovers is always stored non-nil
// so resolution strictly enforces membership and never falls back to channel defaults or stickiness.
func (b *ApprovalBroker) RegisterUserApproval(
	runID, sessionKey, requesterID string,
	isGroup bool,
	req tools.UserApprovalRequest,
) *PendingApproval {
	id := generateApprovalID()
	allowed := make([]string, 0, len(req.ApprovalUsers))
	for _, u := range req.ApprovalUsers {
		u = strings.TrimSpace(u)
		if u == "" || u == "*" || slices.Contains(allowed, u) {
			continue
		}
		allowed = append(allowed, u)
	}
	var detailParts []string
	if r := strings.TrimSpace(req.Reason); r != "" {
		detailParts = append(detailParts, "Reason: "+r)
	}
	if d := strings.TrimSpace(req.Details); d != "" {
		detailParts = append(detailParts, d)
	}
	p := &PendingApproval{
		ID:               id,
		Kind:             ApprovalKindAgent,
		RunID:            runID,
		SessionKey:       sessionKey,
		RequesterID:      requesterID,
		IsGroup:          isGroup,
		AllowedApprovers: allowed,
		AgentName:        strings.TrimSpace(req.AgentName),
		Title:            strings.TrimSpace(req.Title),
		Reason:           strings.TrimSpace(req.Reason),
		Details:          strings.TrimSpace(req.Details),
		Request: tools.ApprovalRequest{
			ToolName: "request_approval",
			Summary:  strings.TrimSpace(req.Title),
			Detail:   strings.Join(detailParts, "\n\n"),
			OneShot:  true,
		},
		CreatedAt: time.Now().UTC(),
		ch:        make(chan approvalOutcome, 1),
	}
	b.mu.Lock()
	b.pending[id] = p
	b.mu.Unlock()
	return p
}

// Cancel removes a pending approval if still unresolved and reports whether this call
// actually canceled it (false means Resolve or an earlier Cancel already claimed it).
func (b *ApprovalBroker) Cancel(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := b.pending[id]; ok && !p.done {
		p.done = true
		delete(b.pending, id)
		return true
	}
	return false
}

// Resolve submits an operator decision for approvalID, validating operator authorization
// against cfg.AllowsApprover when cfg != nil and checkOperator is true.
func (b *ApprovalBroker) Resolve(id string, decision ApprovalDecision, operatorID string, cfg *config.ChannelConfig, checkOperator bool) (*PendingApproval, error) {
	return b.ResolveForRun("", id, decision, operatorID, cfg, checkOperator)
}

// ResolveForRun submits an operator decision for approvalID, additionally requiring that
// runID match PendingApproval.RunID whenever runID is non-empty.
func (b *ApprovalBroker) ResolveForRun(runID, id string, decision ApprovalDecision, operatorID string, cfg *config.ChannelConfig, checkOperator bool) (*PendingApproval, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	p, ok := b.pending[id]
	if !ok || p.done {
		return nil, fmt.Errorf("%w: %q", ErrApprovalNotFound, id)
	}
	if runID != "" && p.RunID != runID {
		return nil, fmt.Errorf("%w: %q does not belong to run %q", ErrApprovalNotFound, id, runID)
	}
	if p.AllowedApprovers != nil || p.Kind == ApprovalKindAgent {
		// Explicit agent approval_users requests ALWAYS enforce exact operator membership
		// (even when checkOperator is false) and never grant sticky session approvals.
		op := strings.TrimSpace(operatorID)
		if op == "" || !slices.Contains(p.AllowedApprovers, op) {
			return nil, fmt.Errorf("%w: operator %q cannot resolve approval %q", ErrUnauthorizedApprover, operatorID, id)
		}
		if decision == DecisionSession {
			decision = DecisionOnce
		}
	} else if checkOperator && cfg != nil && !cfg.AllowsApprover(operatorID, p.RequesterID, p.IsGroup) {
		return nil, fmt.Errorf("%w: operator %q cannot resolve approval %q", ErrUnauthorizedApprover, operatorID, id)
	}
	p.done = true
	delete(b.pending, id)
	if decision == DecisionSession && p.Kind != ApprovalKindAgent {
		if b.sessionAllowed[p.SessionKey] == nil {
			b.sessionAllowed[p.SessionKey] = make(map[string]bool)
		}
		b.sessionAllowed[p.SessionKey][p.Request.ToolName] = true
		if b.state != nil {
			_ = b.state.RecordSessionApproval(p.SessionKey, p.Request.ToolName)
		}
	}
	// Send while holding b.mu (buffered cap 1, never blocks) so Wait() draining p.ch
	// after Cancel()==false is guaranteed to see the winning outcome immediately.
	p.ch <- approvalOutcome{decision: decision, operatorID: operatorID}
	return p, nil
}

// Wait blocks until the pending approval is resolved, ctx is canceled, or timeout elapses.
// On timeout, it returns (DecisionDeny, "", ErrApprovalTimeout). If Resolve won the race
// right as the timer or context fired, the winning decision is honored rather than dropped.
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
		if !b.Cancel(p.ID) {
			select {
			case out := <-p.ch:
				return out.decision, out.operatorID, nil
			default:
			}
		}
		return DecisionDeny, "", ctx.Err()
	case <-timer.C:
		if !b.Cancel(p.ID) {
			select {
			case out := <-p.ch:
				return out.decision, out.operatorID, nil
			default:
			}
		}
		return DecisionDeny, "", ErrApprovalTimeout
	}
}

// BrokerApprover adapts an ApprovalBroker plus a channel-specific prompt sender into tools.Approver.
type BrokerApprover struct {
	Broker      *ApprovalBroker
	RunID       string
	RunIDFunc   func() string
	SessionKey  string
	RequesterID string
	IsGroup     bool
	Timeout     time.Duration
	SendPrompt  func(ctx context.Context, pending *PendingApproval) error
	OnTimeout   func(ctx context.Context, pending *PendingApproval)
	OnCancel    func(ctx context.Context, pending *PendingApproval)
}

// Approve implements tools.Approver.
func (a *BrokerApprover) Approve(ctx context.Context, req tools.ApprovalRequest) (bool, error) {
	if a.Broker == nil {
		return false, nil
	}
	if a.Broker.IsSessionAllowed(a.SessionKey, req.ToolName) {
		return true, nil
	}
	runID := a.RunID
	if runID == "" && a.RunIDFunc != nil {
		runID = a.RunIDFunc()
	}
	p := a.Broker.RegisterWithRun(runID, a.SessionKey, a.RequesterID, a.IsGroup, req)
	if a.SendPrompt != nil {
		if err := a.SendPrompt(ctx, p); err != nil {
			a.Broker.Cancel(p.ID)
			return false, fmt.Errorf("send approval prompt: %w", err)
		}
	}
	decision, _, err := a.Broker.Wait(ctx, p, a.Timeout)
	if err != nil {
		if errors.Is(err, ErrApprovalTimeout) {
			if a.OnTimeout != nil {
				cbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				a.OnTimeout(cbCtx, p)
				cancel()
			}
			return false, ErrApprovalTimeout
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if a.OnCancel != nil {
				cbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				a.OnCancel(cbCtx, p)
				cancel()
			}
			return false, err
		}
		return false, err
	}
	if decision == DecisionOnce || decision == DecisionSession {
		return true, nil
	}
	return false, nil
}

func generateApprovalID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "apr_" + hex.EncodeToString(b[:])
}
