package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

type scriptedProvider struct {
	calls    int
	requests []*llm.GenerateRequest
	script   func(call int, req *llm.GenerateRequest) (*llm.Response, error)
}

func (p *scriptedProvider) Stream(_ context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	p.calls++
	p.requests = append(p.requests, req)
	resp, err := p.script(p.calls, req)
	if err != nil {
		return nil, err
	}
	if emit != nil {
		if txt := resp.Message.TextContent(); txt != "" {
			_ = emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: txt})
		}
	}
	return resp, nil
}

func TestRunnerToolLoopApprovalAndSubagent(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello weft\n"), 0o644)

	model := &config.ModelConfig{
		Name:         "mock-vision",
		Provider:     config.ProviderOpenAI,
		Vision:       true,
		Tools:        true,
		Streaming:    true,
		SystemPrompt: "Model specific hint.",
	}
	nonVisionModel := &config.ModelConfig{
		Name:       "mock-text",
		Provider:   config.ProviderOpenAI,
		Vision:     false,
		Tools:      true,
		SourcePath: "models/mock-text.md",
	}
	mainAgent := &config.AgentConfig{
		Name:         "default",
		Model:        "mock-vision",
		Subagents:    []string{"reviewer"},
		SystemPrompt: "Agent prompt.",
		MaxTurns:     10,
	}
	reviewerAgent := &config.AgentConfig{
		Name:         "reviewer",
		Description:  "Reviews code",
		Model:        "mock-vision",
		Tools:        []string{"read_file"},
		SystemPrompt: "Reviewer prompt.",
		MaxTurns:     5,
	}

	reg := &config.Registry{
		DataDir: dir,
		WorkDir: dir,
		SystemPrompts: []config.PromptFragment{
			{SourcePath: "SYSTEM.md", Content: "Global SYSTEM prompt."},
		},
		AgentsMD: &config.PromptFragment{SourcePath: "AGENTS.md", Content: "Repo AGENTS notes."},
		Models: map[string]*config.ModelConfig{
			"mock-vision": model,
			"mock-text":   nonVisionModel,
		},
		Agents: map[string]*config.AgentConfig{
			"default":  mainAgent,
			"reviewer": reviewerAgent,
		},
		Skills: map[string]*config.SkillConfig{
			"sk1": {Name: "sk1", Description: "Test skill", Body: "Do X"},
		},
	}

	store := session.NewStore(dir)
	uctx, err := session.ResolveUserContext(dir, "cli", dir, dir)
	if err != nil {
		t.Fatalf("ResolveUserContext: %v", err)
	}
	sess, err := store.Create(uctx, session.Meta{Agent: "default", Model: "mock-vision"})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	// Verify prompt composition order
	prompt := ComposeSystemPrompt(reg, mainAgent, model, dir, "cli")
	for _, want := range []string{"Global SYSTEM prompt.", "Agent prompt.", "Model specific hint.", "Repo AGENTS notes.", "<available_skills>", "<available_agents>"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}

	// Scripted provider:
	// Call 1 (main): invokes write_file (denied by approval) + delegate_agent (allowed)
	// Call 2 (reviewer subagent): responds with review result
	// Call 3 (main): sees denied write_file & reviewer result, finishes turn
	prov := &scriptedProvider{
		script: func(call int, req *llm.GenerateRequest) (*llm.Response, error) {
			switch call {
			case 1:
				return &llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Parts: []llm.ContentPart{
							llm.ToolCallPart("c1", "write_file", json.RawMessage(`{"path":"blocked.txt","content":"no"}`)),
							llm.ToolCallPart("c2", "delegate_agent", json.RawMessage(`{"agent":"reviewer","task":"check hello.txt"}`)),
						},
					},
					Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
					StopReason: "tool_calls",
				}, nil
			case 2:
				// Reviewer subagent call
				return &llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("LGTM from reviewer")}},
					Usage:      llm.Usage{InputTokens: 4, OutputTokens: 3},
					StopReason: "stop",
				}, nil
			default:
				// Verify tool results arrived in history
				raw, _ := json.Marshal(req.Messages)
				if !strings.Contains(string(raw), "denied by approval policy") || !strings.Contains(string(raw), "LGTM from reviewer") {
					t.Errorf("expected both denied write_file and reviewer output in messages: %s", string(raw))
				}
				return &llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("All done.")}},
					Usage:      llm.Usage{InputTokens: 20, OutputTokens: 8},
					StopReason: "stop",
				}, nil
			}
		},
	}

	runner := &Runner{
		Registry:     reg,
		Store:        store,
		Tools:        tools.DefaultRegistry(),
		ApprovalMode: tools.ApprovalAsk,
		Approver:     tools.StaticApprover{Allow: false}, // deny mutating write_file
		ProviderFactory: func(*config.ModelConfig) (llm.Provider, error) {
			return prov, nil
		},
	}

	res, err := runner.RunTurn(context.Background(), TurnRequest{
		Session:     sess,
		UserContext: uctx,
		Agent:       mainAgent,
		Model:       model,
		UserParts:   []llm.ContentPart{llm.TextPart("Please check and edit")},
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.FinalMessage.TextContent() != "All done." {
		t.Fatalf("FinalMessage = %q", res.FinalMessage.TextContent())
	}
	if _, err := os.Stat(filepath.Join(dir, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("blocked.txt should not have been created when denied")
	}

	// Verify fail-fast vision check for explicit user images on non-vision model
	_, err = runner.RunTurn(context.Background(), TurnRequest{
		Session:     sess,
		UserContext: uctx,
		Agent:       mainAgent,
		Model:       nonVisionModel,
		UserParts: []llm.ContentPart{
			llm.TextPart("Look"),
			llm.ImagePart("image/png", []byte{1, 2, 3}, "pic.png"),
		},
	})
	if err == nil || !strings.Contains(err.Error(), "does not support images") {
		t.Fatalf("expected vision error for non-vision model, got %v", err)
	}
}
