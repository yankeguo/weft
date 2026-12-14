package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// RequestApprovalTool sends a separate interactive approval card to the active agent's
// configured approval_users and waits for an authorized approver to approve or deny a
// sensitive operation. It is only exposed when the agent configures approval_users.
type RequestApprovalTool struct{}

func (t *RequestApprovalTool) Name() string { return "request_approval" }

func (t *RequestApprovalTool) Description() string {
	return "Send a separate interactive approval card to the agent's configured approval_users and wait for an authorized approver to approve or deny a sensitive operation. Call this before executing sensitive or high-impact operations, and proceed ONLY if the result is APPROVED."
}

// Mutating returns false because request_approval IS the human-in-the-loop approval gate
// itself; gating it behind channel tool-approval mode would block it in readonly mode or
// ask the requester to approve asking the approvers.
func (t *RequestApprovalTool) Mutating() bool { return false }

func (t *RequestApprovalTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "title": {
      "type": "string",
      "description": "Concise title summarizing the sensitive operation requiring approval."
    },
    "reason": {
      "type": "string",
      "description": "Context explaining why this operation is requested, who asked for it, and its expected impact."
    },
    "details": {
      "type": "string",
      "description": "Optional exact technical details (commands, target resources, SQL, diff, parameters) for the approver to review."
    }
  },
  "required": ["title", "reason"]
}`)
}

func (t *RequestApprovalTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Title   string `json:"title"`
		Reason  string `json:"reason"`
		Details string `json:"details"`
	}
	_ = json.Unmarshal(args, &in)
	title := strings.TrimSpace(in.Title)
	summary := "request_approval"
	if title != "" {
		summary = fmt.Sprintf("request_approval %q", truncateApprovalSummary(title, 80))
	}
	var detailParts []string
	if r := strings.TrimSpace(in.Reason); r != "" {
		detailParts = append(detailParts, "Reason: "+r)
	}
	if d := strings.TrimSpace(in.Details); d != "" {
		detailParts = append(detailParts, "Details:\n"+d)
	}
	return summary, strings.Join(detailParts, "\n\n")
}

func (t *RequestApprovalTool) Execute(ctx context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Title   string `json:"title"`
		Reason  string `json:"reason"`
		Details string `json:"details"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	title := strings.TrimSpace(in.Title)
	reason := strings.TrimSpace(in.Reason)
	details := strings.TrimSpace(in.Details)
	if title == "" {
		return ErrorResult("title is required"), nil
	}
	if reason == "" {
		return ErrorResult("reason is required"), nil
	}
	if ectx == nil || ectx.Agent == nil || !ectx.Agent.HasApprovalUsers() {
		return ErrorResult("request_approval is not enabled for this agent (no approval_users configured)"), nil
	}

	// Strictly use the server-configured agent.ApprovalUsers (never LLM-supplied recipients)
	// and fail closed if unresolved or wildcard-only.
	approvers := make([]string, 0, len(ectx.Agent.ApprovalUsers))
	for _, u := range ectx.Agent.ApprovalUsers {
		u = strings.TrimSpace(u)
		if u == "" || u == "*" || slices.Contains(approvers, u) {
			continue
		}
		approvers = append(approvers, u)
	}
	if len(approvers) == 0 {
		return ErrorResult("approval denied: agent approval_users resolved to empty (check ./.env or OS env); do NOT proceed with the sensitive operation"), nil
	}
	if ectx.UserApprovalRequester == nil {
		return ErrorResult("approval unavailable: current runtime or channel does not support sending interactive approval cards to approval_users; do NOT proceed with the sensitive operation"), nil
	}

	res, err := ectx.UserApprovalRequester.RequestUserApproval(ctx, UserApprovalRequest{
		AgentName:     ectx.Agent.Name,
		ApprovalUsers: approvers,
		Title:         title,
		Reason:        reason,
		Details:       details,
	})
	if err != nil {
		if errors.Is(err, ErrApprovalTimeout) {
			return ErrorResult("DENIED (timed out waiting for approval from approval_users). Do NOT proceed with the sensitive operation."), nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Result{}, err
		}
		return ErrorResult(fmt.Sprintf("approval request failed: %v. Do NOT proceed with the sensitive operation.", err)), nil
	}
	if res.Approved {
		who := strings.TrimSpace(res.ApproverID)
		if who == "" {
			who = "authorized approver"
		}
		return TextResult(fmt.Sprintf("APPROVED by %s. You may proceed with the approved operation.", who)), nil
	}
	who := strings.TrimSpace(res.ApproverID)
	if who == "" {
		who = "approver"
	}
	if r := strings.TrimSpace(res.Reason); r != "" {
		return ErrorResult(fmt.Sprintf("DENIED by %s (%s). Do NOT proceed with the sensitive operation.", who, r)), nil
	}
	return ErrorResult(fmt.Sprintf("DENIED by %s. Do NOT proceed with the sensitive operation.", who)), nil
}

func truncateApprovalSummary(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= maxRunes {
		return string(runes)
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}
