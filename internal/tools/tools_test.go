package tools

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
)

func createTestPNG(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
}

func TestFileToolsAndVisionGuard(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "sample.png")
	createTestPNG(t, imgPath)

	ectx := &ExecContext{
		WorkDir: dir,
		Model:   &config.ModelConfig{Name: "vision-model", Vision: true},
	}

	// write_file
	wf := &WriteFileTool{}
	res, err := wf.Execute(context.Background(), ectx, json.RawMessage(`{"path":"sub/hello.txt","content":"line1\nline2\nline3\n"}`))
	if err != nil || res.IsError {
		t.Fatalf("write_file failed: err=%v res=%+v", err, res)
	}

	// edit_file unique match
	ef := &EditFileTool{}
	res, err = ef.Execute(context.Background(), ectx, json.RawMessage(`{"path":"sub/hello.txt","old_text":"line2","new_text":"LINE_TWO"}`))
	if err != nil || res.IsError {
		t.Fatalf("edit_file failed: err=%v res=%+v", err, res)
	}

	// read_file text slicing
	rf := &ReadFileTool{}
	res, err = rf.Execute(context.Background(), ectx, json.RawMessage(`{"path":"sub/hello.txt","offset":2,"limit":2}`))
	if err != nil || res.IsError {
		t.Fatalf("read_file text failed: err=%v res=%+v", err, res)
	}
	if !strings.Contains(res.Parts[0].Text, "2 | LINE_TWO") {
		t.Fatalf("unexpected read_file output: %s", res.Parts[0].Text)
	}

	// read_file image with vision: true
	res, err = rf.Execute(context.Background(), ectx, json.RawMessage(`{"path":"sample.png"}`))
	if err != nil || res.IsError {
		t.Fatalf("read_file image failed: err=%v res=%+v", err, res)
	}
	if len(res.Parts) != 2 || res.Parts[1].Type != llm.PartImage || res.Parts[1].MIMEType != "image/png" {
		t.Fatalf("expected PartImage in tool result, got %+v", res.Parts)
	}

	// read_file image with vision: false returns friendly tool error
	ectx.Model = &config.ModelConfig{Name: "text-only", Vision: false}
	res, err = rf.Execute(context.Background(), ectx, json.RawMessage(`{"path":"sample.png"}`))
	if err != nil || !res.IsError || !strings.Contains(res.Parts[0].Text, "does not support vision") {
		t.Fatalf("expected vision error, got err=%v res=%+v", err, res)
	}
}

func TestGlobGrepBashSkillAndDelegate(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "a", "b", "code.go"), []byte("package b\nfunc HelloWorld() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "notes.md"), []byte("hello markdown\n"), 0o644)

	ectx := &ExecContext{
		WorkDir: dir,
		Agent: &config.AgentConfig{
			Name:      "main",
			Skills:    []string{"my-skill"},
			Subagents: []string{"helper"},
		},
		Skills: map[string]*config.SkillConfig{
			"my-skill": {
				Name:    "my-skill",
				BaseDir: filepath.Join(dir, "skills", "my-skill"),
				Body:    "Skill body instructions",
				Files:   []string{"scripts/run.sh"},
			},
		},
		Subagents: map[string]*config.AgentConfig{
			"helper": {Name: "helper"},
		},
		SubagentRunner: mockSubagentRunner{},
		MaxDepth:       2,
	}

	// glob **
	gt := &GlobTool{}
	res, _ := gt.Execute(context.Background(), ectx, json.RawMessage(`{"pattern":"**/*.go"}`))
	if res.IsError || strings.TrimSpace(res.Parts[0].Text) != "a/b/code.go" {
		t.Fatalf("glob got %+v", res)
	}

	// grep ignore_case + glob filter
	gr := &GrepTool{}
	res, _ = gr.Execute(context.Background(), ectx, json.RawMessage(`{"pattern":"helloworld","ignore_case":true,"glob":"*.go"}`))
	if res.IsError || !strings.Contains(res.Parts[0].Text, "a/b/code.go:2:") {
		t.Fatalf("grep got %+v", res)
	}

	// bash normal + timeout process group kill
	bt := &BashTool{}
	res, err := bt.Execute(context.Background(), ectx, json.RawMessage(`{"command":"echo weft-ok"}`))
	if err != nil || res.IsError || !strings.Contains(res.Parts[0].Text, "weft-ok") {
		t.Fatalf("bash echo failed: err=%v res=%+v", err, res)
	}
	res, err = bt.Execute(context.Background(), ectx, json.RawMessage(`{"command":"sleep 5","timeout_seconds":1}`))
	if err != nil || !res.IsError || !strings.Contains(res.Parts[0].Text, "timed out") {
		t.Fatalf("expected timeout error, got err=%v res=%+v", err, res)
	}

	// load_skill allowed vs disallowed
	sk := &LoadSkillTool{}
	res, _ = sk.Execute(context.Background(), ectx, json.RawMessage(`{"name":"my-skill"}`))
	if res.IsError || !strings.Contains(res.Parts[0].Text, "Skill body instructions") {
		t.Fatalf("load_skill failed: %+v", res)
	}
	res, _ = sk.Execute(context.Background(), ectx, json.RawMessage(`{"name":"other"}`))
	if !res.IsError {
		t.Fatalf("expected disallowed skill error")
	}

	// delegate_agent success + max depth guard
	dt := &DelegateAgentTool{}
	res, _ = dt.Execute(context.Background(), ectx, json.RawMessage(`{"agent":"helper","task":"check"}`))
	if res.IsError || res.Parts[0].Text != "delegated:helper:check:depth=1" {
		t.Fatalf("delegate_agent failed: %+v", res)
	}
	ectx.Depth = 2
	res, _ = dt.Execute(context.Background(), ectx, json.RawMessage(`{"agent":"helper","task":"check"}`))
	if !res.IsError || !strings.Contains(res.Parts[0].Text, "maximum subagent delegation depth") {
		t.Fatalf("expected depth guard error, got %+v", res)
	}
}

type mockSubagentRunner struct{}

func (mockSubagentRunner) RunSubagent(_ context.Context, targetAgent, task string, depth int) (string, error) {
	return "delegated:" + targetAgent + ":" + task + ":depth=" + string(rune('0'+depth)), nil
}

func TestHeadTailBufferAndUTF8SafeTruncation(t *testing.T) {
	// Write > 1KB of multi-byte Chinese characters into a small 100-byte headTailBuffer.
	buf := newHeadTailBuffer(100)
	chunk := strings.Repeat("你好世界测试", 20) // 18 bytes * 20 = 360 bytes per write
	for range 5 {
		if _, err := buf.Write([]byte(chunk)); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
	}
	out := buf.String()
	if !utf8.ValidString(out) {
		t.Fatalf("headTailBuffer produced invalid UTF-8: %q", out)
	}
	if !strings.Contains(out, "bytes omitted") {
		t.Fatalf("expected omission marker, got: %q", out)
	}

	// Verify ReadFileTool truncates long UTF-8 lines without splitting runes.
	dir := t.TempDir()
	longUTF8 := strings.Repeat("汉", maxReadLineChars+50)
	_ = os.WriteFile(filepath.Join(dir, "zh.txt"), []byte(longUTF8+"\n"), 0o644)
	rf := &ReadFileTool{}
	res, err := rf.Execute(context.Background(), &ExecContext{WorkDir: dir}, json.RawMessage(`{"path":"zh.txt"}`))
	if err != nil || res.IsError {
		t.Fatalf("read_file zh.txt failed: err=%v res=%+v", err, res)
	}
	if !utf8.ValidString(res.Parts[0].Text) || !strings.Contains(res.Parts[0].Text, "[truncated]") {
		t.Fatalf("expected valid UTF-8 truncated line, got valid=%v", utf8.ValidString(res.Parts[0].Text))
	}
}

func TestSandboxedToolsBlockEscapeAndScrubEnv(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "alice", "workspace")
	home := filepath.Join(root, "alice", "home")
	tmp := filepath.Join(root, "alice", "tmp")
	bobWS := filepath.Join(root, "bob", "workspace")
	skillDir := filepath.Join(root, "skills", "demo")
	for _, d := range []string{ws, home, tmp, bobWS, skillDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(bobWS, "secret.txt"), []byte("BOB_ONLY\n"), 0o600)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("DEMO_SKILL_BODY\n"), 0o644)
	_ = os.Symlink(filepath.Join(bobWS, "secret.txt"), filepath.Join(ws, "escape.txt"))

	skills := map[string]*config.SkillConfig{
		"demo": {Name: "demo", BaseDir: skillDir},
	}
	sbFS, err := sandbox.OpenFS(ws, skills, sandbox.Credential{})
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	defer sbFS.Close()

	iso := &sandbox.UserIsolation{
		Mode:    sandbox.ModeOff,
		User:    "alice",
		RootDir: root,
		WorkDir: ws,
		HomeDir: home,
		TmpDir:  tmp,
	}
	ectx := &ExecContext{
		User:      "alice",
		WorkDir:   ws,
		Skills:    skills,
		Sandbox:   sbFS,
		Isolation: iso,
	}

	// Write + Edit + Read + Glob + Grep inside workspace succeed.
	wf := &WriteFileTool{}
	if res, err := wf.Execute(context.Background(), ectx, json.RawMessage(`{"path":"notes/a.txt","content":"hello world\n"}`)); err != nil || res.IsError {
		t.Fatalf("sandbox write_file failed: err=%v res=%+v", err, res)
	}
	ef := &EditFileTool{}
	if res, err := ef.Execute(context.Background(), ectx, json.RawMessage(`{"path":"notes/a.txt","old_text":"world","new_text":"weft"}`)); err != nil || res.IsError {
		t.Fatalf("sandbox edit_file failed: err=%v res=%+v", err, res)
	}
	rf := &ReadFileTool{}
	if res, err := rf.Execute(context.Background(), ectx, json.RawMessage(`{"path":"notes/a.txt"}`)); err != nil || res.IsError || !strings.Contains(res.Parts[0].Text, "hello weft") {
		t.Fatalf("sandbox read_file failed: err=%v res=%+v", err, res)
	}

	// Permitted skill is readable but not writable.
	skillArgs, _ := json.Marshal(map[string]string{"path": filepath.Join(skillDir, "SKILL.md")})
	if res, err := rf.Execute(context.Background(), ectx, skillArgs); err != nil || res.IsError || !strings.Contains(res.Parts[0].Text, "DEMO_SKILL_BODY") {
		t.Fatalf("expected permitted skill to be readable: err=%v res=%+v", err, res)
	}
	skillWriteArgs, _ := json.Marshal(map[string]string{"path": filepath.Join(skillDir, "evil.txt"), "content": "x"})
	if res, err := wf.Execute(context.Background(), ectx, skillWriteArgs); err != nil || !res.IsError {
		t.Fatalf("expected write to read-only skill to fail: err=%v res=%+v", err, res)
	}

	// Symlink escape & .. escape are blocked across read/glob/grep/bash-workdir.
	if res, err := rf.Execute(context.Background(), ectx, json.RawMessage(`{"path":"escape.txt"}`)); err != nil || !res.IsError {
		t.Fatalf("expected read_file symlink escape to fail: err=%v res=%+v", err, res)
	}
	gt := &GlobTool{}
	if res, err := gt.Execute(context.Background(), ectx, json.RawMessage(`{"pattern":"**/*"}`)); err != nil || res.IsError || strings.Contains(res.Parts[0].Text, "escape.txt") {
		t.Fatalf("glob should not expose escaping symlink: err=%v res=%+v", err, res)
	}
	gr := &GrepTool{}
	if res, err := gr.Execute(context.Background(), ectx, json.RawMessage(`{"pattern":"BOB_ONLY"}`)); err != nil || res.IsError || !strings.Contains(res.Parts[0].Text, "No matches found") || strings.Contains(res.Parts[0].Text, "escape.txt") {
		t.Fatalf("grep should not match escaping symlink: err=%v res=%+v", err, res)
	}

	// Bash scrubs secret env vars and rejects out-of-workspace workdir.
	t.Setenv("ANTHROPIC_API_KEY", "sk-should-not-leak")
	bt := &BashTool{}
	if res, err := bt.Execute(context.Background(), ectx, json.RawMessage(`{"command":"env"}`)); err != nil || res.IsError || strings.Contains(res.Parts[0].Text, "sk-should-not-leak") {
		t.Fatalf("bash leaked secret env var: err=%v res=%+v", err, res)
	}
	badWDArgs, _ := json.Marshal(map[string]string{"command": "pwd", "workdir": bobWS})
	if res, err := bt.Execute(context.Background(), ectx, badWDArgs); err != nil || !res.IsError {
		t.Fatalf("expected bash with out-of-workspace workdir to fail: err=%v res=%+v", err, res)
	}
}

func TestToolsHardeningRequiredFieldsCRLFImagesGlobAndFIFO(t *testing.T) {
	dir := t.TempDir()
	ectx := &ExecContext{WorkDir: dir, Model: &config.ModelConfig{Vision: true}}

	// 1. write_file missing content and edit_file missing new_text must error instead of silently using "".
	wf := &WriteFileTool{}
	if res, err := wf.Execute(context.Background(), ectx, json.RawMessage(`{"path":"a.txt"}`)); err != nil || !res.IsError {
		t.Fatalf("expected write_file missing content to error, got err=%v res=%+v", err, res)
	}

	crlfPath := filepath.Join(dir, "crlf.txt")
	if err := os.WriteFile(crlfPath, []byte("line1\r\nline2\r\nline3\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ef := &EditFileTool{}
	if res, err := ef.Execute(context.Background(), ectx, json.RawMessage(`{"path":"crlf.txt","old_text":"line2"}`)); err != nil || !res.IsError {
		t.Fatalf("expected edit_file missing new_text to error, got err=%v res=%+v", err, res)
	}
	// CRLF matching with LF input should preserve CRLF endings.
	if res, err := ef.Execute(context.Background(), ectx, json.RawMessage(`{"path":"crlf.txt","old_text":"line1\nline2","new_text":"LINE1\nLINE2"}`)); err != nil || res.IsError {
		t.Fatalf("expected CRLF edit_file to succeed, got err=%v res=%+v", err, res)
	}
	gotCRLF, _ := os.ReadFile(crlfPath)
	if string(gotCRLF) != "LINE1\r\nLINE2\r\nline3\r\n" {
		t.Fatalf("expected CRLF preserved, got %q", string(gotCRLF))
	}

	// 2. Fake .png file with non-image bytes must NOT be loaded as an image.
	fakePNG := filepath.Join(dir, "fake.png")
	_ = os.WriteFile(fakePNG, []byte("not a real png"), 0o644)
	if _, err := LoadImageFile(fakePNG); err == nil {
		t.Fatalf("expected LoadImageFile to reject non-PNG bytes with .png extension")
	}

	// 3. Invalid glob pattern errors; repeated ** does not hang exponentially.
	gt := &GlobTool{}
	if res, err := gt.Execute(context.Background(), ectx, json.RawMessage(`{"pattern":"[bad"}`)); err != nil || !res.IsError {
		t.Fatalf("expected invalid glob pattern error, got err=%v res=%+v", err, res)
	}
	if matchGlob("**/**/**/**/**/**/**/nope", "a/b/c/d/e/f/g/h/i/j/k/l/m/n/o") {
		t.Fatalf("unexpected glob match")
	}

	// 4. FIFO special file must fail immediately instead of blocking forever.
	fifoPath := filepath.Join(dir, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err == nil {
		rf := &ReadFileTool{}
		if res, err := rf.Execute(context.Background(), ectx, json.RawMessage(`{"path":"pipe.fifo"}`)); err != nil || !res.IsError {
			t.Fatalf("expected read_file on FIFO to fail without blocking, got err=%v res=%+v", err, res)
		}
	}
}

type stubUserApprovalRequester struct {
	gotReq UserApprovalRequest
	res    UserApprovalResult
	err    error
}

func (s *stubUserApprovalRequester) RequestUserApproval(_ context.Context, req UserApprovalRequest) (UserApprovalResult, error) {
	s.gotReq = req
	return s.res, s.err
}

func TestRequestApprovalToolVisibilityAndBehavior(t *testing.T) {
	reg := DefaultRegistry()

	// 1. Visibility in DefinitionsFor: hidden without approval_users, shown with approval_users, respects disallowed_tools.
	hasTool := func(ag *config.AgentConfig) bool {
		for _, d := range reg.DefinitionsFor(ag, false, false) {
			if d.Name == "request_approval" {
				return true
			}
		}
		return false
	}
	if hasTool(&config.AgentConfig{Name: "plain"}) {
		t.Fatal("request_approval must not be exposed when agent has no approval_users")
	}
	if !hasTool(&config.AgentConfig{Name: "ops", ApprovalUsers: []string{"ou_lead"}}) {
		t.Fatal("request_approval must be exposed when agent configures approval_users")
	}
	if hasTool(&config.AgentConfig{Name: "blocked", ApprovalUsers: []string{"ou_lead"}, DisallowedTools: []string{"request_approval"}}) {
		t.Fatal("request_approval must respect agent disallowed_tools")
	}

	tool := &RequestApprovalTool{}
	if tool.Mutating() {
		t.Fatal("request_approval must not be Mutating()")
	}
	sum, det := tool.Summarize(json.RawMessage(`{"title":"Drop table","reason":"Cleanup old data","details":"DROP TABLE logs;"}`))
	if !strings.Contains(sum, "Drop table") || !strings.Contains(det, "DROP TABLE logs;") {
		t.Fatalf("unexpected Summarize: sum=%q det=%q", sum, det)
	}

	// 2. Approved outcome forwards server-configured approval_users (filtering out "*" and duplicates).
	stub := &stubUserApprovalRequester{res: UserApprovalResult{Approved: true, ApproverID: "ou_lead1"}}
	ectx := &ExecContext{
		Agent:                 &config.AgentConfig{Name: "ops", ApprovalUsers: []string{"ou_lead1", "*", "ou_lead2", "ou_lead1"}},
		UserApprovalRequester: stub,
	}
	res, err := tool.Execute(context.Background(), ectx, json.RawMessage(`{"title":"Deploy prod","reason":"Release v2","details":"kubectl apply -f prod.yaml"}`))
	if err != nil || res.IsError || !strings.Contains(res.Parts[0].Text, "APPROVED by ou_lead1") {
		t.Fatalf("expected APPROVED result, got res=%+v err=%v", res, err)
	}
	if stub.gotReq.AgentName != "ops" || strings.Join(stub.gotReq.ApprovalUsers, ",") != "ou_lead1,ou_lead2" {
		t.Fatalf("unexpected forwarded request: %+v", stub.gotReq)
	}

	// 3. Denied outcome returns IsError=true.
	stub.res = UserApprovalResult{Approved: false, ApproverID: "ou_lead2"}
	res, err = tool.Execute(context.Background(), ectx, json.RawMessage(`{"title":"Deploy prod","reason":"Release v2"}`))
	if err != nil || !res.IsError || !strings.Contains(res.Parts[0].Text, "DENIED by ou_lead2") {
		t.Fatalf("expected DENIED error result, got res=%+v err=%v", res, err)
	}

	// 4. Timeout returns IsError=true without aborting the turn.
	stub.res = UserApprovalResult{}
	stub.err = ErrApprovalTimeout
	res, err = tool.Execute(context.Background(), ectx, json.RawMessage(`{"title":"Deploy prod","reason":"Release v2"}`))
	if err != nil || !res.IsError || !strings.Contains(res.Parts[0].Text, "timed out") {
		t.Fatalf("expected timeout error result, got res=%+v err=%v", res, err)
	}

	// 5. Context cancellation propagates as fatal turn error.
	stub.err = context.Canceled
	if _, err := tool.Execute(context.Background(), ectx, json.RawMessage(`{"title":"Deploy prod","reason":"Release v2"}`)); err != context.Canceled {
		t.Fatalf("expected context.Canceled propagation, got %v", err)
	}

	// 6. Fail-closed when RawApprovalUsers resolved to empty or UserApprovalRequester is nil.
	fcCtx := &ExecContext{
		Agent:                 &config.AgentConfig{Name: "fc", RawApprovalUsers: []string{"${UNSET}"}},
		UserApprovalRequester: stub,
	}
	if res, err := tool.Execute(context.Background(), fcCtx, json.RawMessage(`{"title":"X","reason":"Y"}`)); err != nil || !res.IsError || !strings.Contains(res.Parts[0].Text, "resolved to empty") {
		t.Fatalf("expected fail-closed empty approval_users error, got res=%+v err=%v", res, err)
	}
	noReqCtx := &ExecContext{Agent: &config.AgentConfig{Name: "ops", ApprovalUsers: []string{"ou_lead1"}}}
	if res, err := tool.Execute(context.Background(), noReqCtx, json.RawMessage(`{"title":"X","reason":"Y"}`)); err != nil || !res.IsError || !strings.Contains(res.Parts[0].Text, "approval unavailable") {
		t.Fatalf("expected unavailable error without requester, got res=%+v err=%v", res, err)
	}
}
