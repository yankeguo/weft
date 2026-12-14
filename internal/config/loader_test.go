package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadRootAndValidate(t *testing.T) {
	root := t.TempDir()

	if IsWeftRoot(root) {
		t.Fatalf("empty dir should not be a weft root")
	}

	writeFile(t, filepath.Join(root, ".env"), "SHARED_KEY=from-dotenv\n")
	writeFile(t, filepath.Join(root, "models", "claude.md"), `---
provider: anthropic
model: claude-sonnet-4-6
api_key: ${SHARED_KEY}
default: true
vision: true
thinking:
  effort: high
  budget_tokens: 4000
max_tokens: 16384
extra_body:
  foo: bar
---
Model specific prompt
`)
	writeFile(t, filepath.Join(root, "models", "openai", "gpt-5.md"), `---
provider: openai-responses
model: gpt-5
api_key: ${MISSING_KEY}
vision: true
thinking: xhigh
---
Nested model body
`)
	writeFile(t, filepath.Join(root, "agents", "coder.md"), `---
default: true
description: Coding specialist
model: claude
tools:
  - read_file
  - write_file
disallowed_tools:
  - write_file
skills:
  - demo-skill
subagents:
  - reviewer
max_turns: 20
---
You are a coder.
`)
	writeFile(t, filepath.Join(root, "agents", "reviewer.md"), `---
description: Reviewer
---
Review carefully.
`)
	writeFile(t, filepath.Join(root, "skills", "demo-skill", "SKILL.md"), `---
name: demo-skill
description: Demo skill instructions
---
Follow these steps.
`)
	writeFile(t, filepath.Join(root, "skills", "demo-skill", "scripts", "run.sh"), "#!/bin/sh\necho hi\n")

	if !IsWeftRoot(root) {
		t.Fatalf("expected IsWeftRoot(root) == true")
	}

	reg, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// Verify model front matter & body
	claude, ok := reg.Models["claude"]
	if !ok {
		t.Fatalf("missing model claude")
	}
	if claude.Provider != ProviderAnthropic || claude.APIKey != "from-dotenv" || !claude.Vision || !claude.Default {
		t.Fatalf("unexpected claude model: %+v", claude)
	}
	if !claude.Thinking.Enabled || claude.Thinking.Effort != EffortHigh || claude.Thinking.BudgetTokens != 4000 {
		t.Fatalf("unexpected thinking config: %+v", claude.Thinking)
	}
	if claude.SystemPrompt != "Model specific prompt" {
		t.Fatalf("unexpected model body: %q", claude.SystemPrompt)
	}

	// Verify nested model name
	nested, ok := reg.Models["openai/gpt-5"]
	if !ok {
		t.Fatalf("missing nested model openai/gpt-5; got %v", reg.ModelNames())
	}
	if !slices.Equal(nested.MissingEnvVars, []string{"MISSING_KEY"}) {
		t.Fatalf("MissingEnvVars = %v, want [MISSING_KEY]", nested.MissingEnvVars)
	}
	if !nested.Thinking.Enabled || nested.Thinking.Effort != EffortXHigh {
		t.Fatalf("nested thinking = %+v", nested.Thinking)
	}

	// Verify default agent resolved from front matter `default: true` (even though named "coder")
	defAg, err := reg.ResolveAgent("")
	if err != nil || defAg.Name != "coder" {
		t.Fatalf("ResolveAgent('') = %+v, %v; want coder", defAg, err)
	}
	if !defAg.AllowsTool("read_file") || defAg.AllowsTool("write_file") || defAg.AllowsTool("bash") {
		t.Fatalf("unexpected coder tool permissions")
	}
	if !defAg.AllowsSkill("demo-skill") || defAg.AllowsSkill("other") {
		t.Fatalf("unexpected coder skill permissions")
	}
	if !defAg.AllowsSubagent("reviewer") || defAg.AllowsSubagent("coder") {
		t.Fatalf("unexpected coder subagent permissions")
	}

	// Verify model binding: explicit agent model vs fallback to default: true model
	boundModel, err := reg.ResolveModel(defAg)
	if err != nil || boundModel.Name != "claude" {
		t.Fatalf("ResolveModel(coder) = %+v, %v; want claude", boundModel, err)
	}
	fallbackModel, err := reg.ResolveModel(reg.Agents["reviewer"])
	if err != nil || fallbackModel.Name != "claude" {
		t.Fatalf("ResolveModel(reviewer) = %+v, %v; want default claude", fallbackModel, err)
	}

	// Verify skill discovery and companion files
	sk, ok := reg.Skills["demo-skill"]
	if !ok {
		t.Fatalf("missing demo-skill")
	}
	if !slices.Equal(sk.Files, []string{"scripts/run.sh"}) {
		t.Fatalf("skill files = %v, want [scripts/run.sh]", sk.Files)
	}

	// Verify validation detects missing env var as warning, no errors
	diags := reg.Validate()
	if HasErrors(diags) {
		t.Fatalf("unexpected validation errors: %v", diags)
	}
	if len(diags) != 1 || diags[0].Severity != "warning" {
		t.Fatalf("expected 1 warning diagnostic, got %v", diags)
	}
}

func TestValidateDetectsMissingDefaultModelAndBrokenRefs(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "models", "m1.md"), `---
provider: openai
model: gpt-5
api_key: sk-hardcoded-oops
---
`)
	writeFile(t, filepath.Join(root, "agents", "broken.md"), `---
description: Broken agent
tools:
  - read_file
  - typo_tool
skills:
  - missing-skill
subagents:
  - broken
---
`)
	reg, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	diags := reg.Validate()
	var joined []string
	for _, d := range diags {
		joined = append(joined, d.String())
	}
	all := strings.Join(joined, "\n")
	for _, want := range []string{
		"does not specify a model and no model in ./models/ is marked default: true",
		"unknown skill \"missing-skill\"",
		"unknown tool \"typo_tool\"",
		"lists itself in subagents",
		"hardcoded api_key",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("expected diagnostic %q in:\n%s", want, all)
		}
	}
}

func TestLoadMCPServersAndValidation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OS_MCP_TOKEN", "from-os-env")

	writeFile(t, filepath.Join(root, ".env"), "DOTENV_MCP_TOKEN=from-dotenv\n")
	writeFile(t, filepath.Join(root, "models", "m.md"), "---\nprovider: openai\nmodel: gpt-5\ndefault: true\n---\n")

	// Valid stdio, sse, and nested streamable-http (via alias `http`) MCP servers.
	writeFile(t, filepath.Join(root, "mcp_servers", "local.md"), `---
transport: stdio
description: Local stdio tool
command: python3
args:
  - "-m"
  - "my_server"
env:
  API_TOKEN: ${DOTENV_MCP_TOKEN}
  MISSING_VAR: ${UNSET_STDIO_VAR}
timeout: 30s
approval: ask
tools:
  - "read_*"
disallowed_tools:
  - "read_secret"
---
Prefer calling read_summary first.
`)
	writeFile(t, filepath.Join(root, "mcp_servers", "legacy.md"), `---
transport: sse
url: https://mcp.example.com/sse
headers:
  Authorization: Bearer ${OS_MCP_TOKEN}
enabled: false
approval: never
---
`)
	writeFile(t, filepath.Join(root, "mcp_servers", "corp", "github.md"), `---
transport: http
url: https://api.githubcopilot.com/mcp/
headers:
  Authorization: Bearer ${OS_MCP_TOKEN}
approval: always
scope: session
---
Use for PR lookups.
`)

	// Agents testing mcp_servers: omitted (nil -> all), [] (none), and explicit list + mcp__* tool glob.
	writeFile(t, filepath.Join(root, "agents", "all.md"), `---
default: true
description: All MCP servers
tools:
  - read_file
  - "mcp__corp_github__*"
---
Hi
`)
	writeFile(t, filepath.Join(root, "agents", "none.md"), `---
description: No MCP servers
mcp_servers: []
---
Hi
`)
	writeFile(t, filepath.Join(root, "agents", "scoped.md"), `---
description: Scoped MCP servers
mcp_servers:
  - local
  - ghost-server
---
Hi
`)

	reg, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if got := reg.MCPServerNames(); !slices.Equal(got, []string{"corp/github", "legacy", "local"}) {
		t.Fatalf("MCPServerNames = %v", got)
	}
	local := reg.MCPServers["local"]
	if local.Transport != MCPTransportStdio || !local.Enabled || local.Env["API_TOKEN"] != "from-dotenv" || local.Instructions != "Prefer calling read_summary first." {
		t.Fatalf("unexpected local mcp server: %+v", local)
	}
	if !local.AllowsTool("read_file") || local.AllowsTool("read_secret") || local.AllowsTool("write_file") {
		t.Fatalf("unexpected local AllowsTool behavior")
	}
	if !slices.Equal(local.MissingEnvVars, []string{"UNSET_STDIO_VAR"}) {
		t.Fatalf("MissingEnvVars = %v", local.MissingEnvVars)
	}

	legacy := reg.MCPServers["legacy"]
	if legacy.Enabled || legacy.Transport != MCPTransportSSE || legacy.Headers["Authorization"] != "Bearer from-os-env" {
		t.Fatalf("unexpected legacy mcp server: %+v", legacy)
	}

	gh := reg.MCPServers["corp/github"]
	if gh.Transport != MCPTransportStreamableHTTP || !gh.Enabled || gh.EffectiveApproval() != MCPApprovalAlways || gh.EffectiveScope() != MCPScopeSession {
		t.Fatalf("unexpected corp/github mcp server: %+v", gh)
	}
	if local.EffectiveScope() != MCPScopeUser {
		t.Fatalf("expected default scope=user for local, got %q", local.EffectiveScope())
	}

	// Agent MCP binding & glob tool permissions
	if !reg.Agents["all"].AllowsMCPServer("local") || !reg.Agents["all"].AllowsMCPServer("corp/github") {
		t.Fatalf("agent omitting mcp_servers should allow all servers")
	}
	if !reg.Agents["all"].AllowsTool("mcp__corp_github__list_prs") || reg.Agents["all"].AllowsTool("mcp__local__foo") {
		t.Fatalf("unexpected glob AllowsTool on agent all")
	}
	if reg.Agents["none"].AllowsMCPServer("local") {
		t.Fatalf("agent with mcp_servers: [] must disallow all MCP servers")
	}
	if !reg.Agents["scoped"].AllowsMCPServer("local") || reg.Agents["scoped"].AllowsMCPServer("corp/github") {
		t.Fatalf("unexpected scoped agent AllowsMCPServer")
	}

	// Validation: no errors, should warn on UNSET_STDIO_VAR and unknown mcp_server "ghost-server",
	// and must NOT emit an unknown tool warning for "mcp__corp_github__*".
	diags := reg.Validate()
	if HasErrors(diags) {
		t.Fatalf("expected no validation errors, got %v", diags)
	}
	var lines []string
	for _, d := range diags {
		lines = append(lines, d.String())
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "UNSET_STDIO_VAR") || !strings.Contains(joined, `unknown mcp_server "ghost-server"`) {
		t.Fatalf("missing expected MCP warnings in:\n%s", joined)
	}
	if strings.Contains(joined, "unknown tool") {
		t.Fatalf("should not warn about mcp__* tool pattern:\n%s", joined)
	}

	// Broken MCP server definitions should yield validation errors + hardcoded secret warnings.
	writeFile(t, filepath.Join(root, "mcp_servers", "broken_stdio.md"), "---\ntransport: stdio\napproval: bogus\nscope: global\nenv:\n  KEY: sk-hardcoded\n---\n")
	writeFile(t, filepath.Join(root, "mcp_servers", "broken_http.md"), "---\ntransport: streamable-http\nurl: ftp://invalid\nheaders:\n  Authorization: Bearer raw-hardcoded-token\n---\n")
	reg2, err := Load(root)
	if err != nil {
		t.Fatalf("Load2 failed: %v", err)
	}
	diags2 := reg2.Validate()
	var lines2 []string
	for _, d := range diags2 {
		lines2 = append(lines2, d.String())
	}
	joined2 := strings.Join(lines2, "\n")
	for _, want := range []string{
		"requires a non-empty command",
		`invalid approval "bogus"`,
		`invalid scope "global"`,
		"requires a valid http(s) url",
		`env "KEY" appears to contain a hardcoded secret`,
		`header "Authorization" appears to contain a hardcoded secret`,
	} {
		if !strings.Contains(joined2, want) {
			t.Fatalf("expected diagnostic %q in:\n%s", want, joined2)
		}
	}
}

func TestEffectiveThinkingValidationAndSecretSafeSummary(t *testing.T) {
	// Effort override clears inherited BudgetTokens so Anthropic/Gemini honor the effort.
	m := &ModelConfig{
		Thinking: ThinkingConfig{Enabled: true, BudgetTokens: 8192, Explicit: true},
	}
	eff := m.EffectiveThinking(&ThinkingConfig{Enabled: true, Effort: EffortLow, Explicit: true})
	if !eff.Enabled || eff.Effort != EffortLow || eff.BudgetTokens != 0 {
		t.Fatalf("expected BudgetTokens cleared on effort override, got %+v", eff)
	}

	// Secret-safe TargetSummary must not leak expanded URL query tokens or secret args.
	root := t.TempDir()
	t.Setenv("MCP_SECRET_TOKEN", "super-secret-value-123")
	writeFile(t, filepath.Join(root, "mcp_servers", "remote.md"), "---\ntransport: streamable-http\nurl: https://mcp.example.com/mcp?token=${MCP_SECRET_TOKEN}\n---\n")
	writeFile(t, filepath.Join(root, "mcp_servers", "cli.md"), "---\ntransport: stdio\ncommand: tool\nargs:\n  - --token=${MCP_SECRET_TOKEN}\n---\n")
	writeFile(t, filepath.Join(root, "models", "m.md"), "---\nprovider: openai\nmodel: gpt-5\ndefault: true\n---\n")
	writeFile(t, filepath.Join(root, "agents", "badglob.md"), "---\ndescription: Bad glob\ndisallowed_tools:\n  - \"[unclosed\"\n---\nHi\n")

	reg, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if sum := reg.MCPServers["remote"].TargetSummary(); strings.Contains(sum, "super-secret-value-123") {
		t.Fatalf("HTTP TargetSummary leaked secret: %q", sum)
	}
	if sum := reg.MCPServers["cli"].TargetSummary(); strings.Contains(sum, "super-secret-value-123") {
		t.Fatalf("stdio TargetSummary leaked secret: %q", sum)
	}

	diags := reg.Validate()
	if !HasErrors(diags) {
		t.Fatalf("expected validation error for invalid disallowed_tools glob, got %v", diags)
	}
	foundGlobErr := false
	for _, d := range diags {
		if d.Severity == "error" && strings.Contains(d.Message, "invalid glob pattern") && strings.Contains(d.Message, "disallowed_tools") {
			foundGlobErr = true
		}
	}
	if !foundGlobErr {
		t.Fatalf("missing invalid glob diagnostic in %v", diags)
	}
}

func TestLoadChannelsAndValidate(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ".env"), strings.Join([]string{
		"FS_APP_ID=cli_test_id",
		"FS_APP_SECRET=fs_secret_val",
		"WC_BOT_ID=aibot_123456",
		"WC_BOT_SECRET=wc_secret_val",
		"DT_CLIENT_ID=ding_cid_123",
		"DT_CLIENT_SECRET=dt_secret_val",
		"HTTP_TOK=http_tok_val",
	}, "\n")+"\n")
	writeFile(t, filepath.Join(root, "models", "m.md"), "---\nprovider: openai\nmodel: gpt-5\ndefault: true\n---\n")
	writeFile(t, filepath.Join(root, "agents", "default.md"), `---
default: true
description: General
tools:
  - "*"
  - channel__*
---
Hi
`)
	writeFile(t, filepath.Join(root, "agents", "group.md"), "---\ndescription: Group bot\n---\nGroup\n")

	writeFile(t, filepath.Join(root, "channels", "feishu.md"), `---
type: feishu
description: Feishu office bot
app_id: ${FS_APP_ID}
app_secret: ${FS_APP_SECRET}
agent: default
approval: ask
group_approval: readonly
group_policy: mention
allow_users: ["ou_1", "ou_2"]
approval_users: ["ou_admin"]
---
Keep answers crisp for Feishu cards.
`)
	writeFile(t, filepath.Join(root, "channels", "feishu-2.md"), `---
type: feishu
description: Feishu group specialist bot
app_id: cli_second_bot
app_secret: ${FS_APP_SECRET}
agent: group
---
Second Feishu bot bound to group agent.
`)
	writeFile(t, filepath.Join(root, "channels", "corp", "wecom.md"), `---
type: wecom
bot_id: ${WC_BOT_ID}
secret: ${WC_BOT_SECRET}
agent: default
welcome_message: 你好，我是企微智能助手
---
Keep answers concise for WeCom AI Bot.
`)
	writeFile(t, filepath.Join(root, "channels", "ding.md"), `---
type: dingtalk
client_id: ${DT_CLIENT_ID}
client_secret: ${DT_CLIENT_SECRET}
card_template_id: 382e4302-551d-4880-bf29-a30acfab2e71.schema
agent: default
---
Keep answers crisp for DingTalk.
`)
	writeFile(t, filepath.Join(root, "channels", "api.md"), `---
type: http
path_prefix: /api/v1
auth_token: ${HTTP_TOK}
---
`)

	if !IsWeftRoot(root) {
		t.Fatalf("expected IsWeftRoot true")
	}

	reg, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(reg.Channels) != 5 {
		t.Fatalf("expected 5 channels, got %d (%v)", len(reg.Channels), reg.ChannelNames())
	}

	fs := reg.Channels["feishu"]
	if fs == nil || fs.Type != ChannelTypeFeishu || fs.AppID != "cli_test_id" || fs.AppSecret != "fs_secret_val" {
		t.Fatalf("unexpected feishu channel: %+v", fs)
	}
	if fs.EffectiveAgent() != "default" || reg.Channels["feishu-2"].EffectiveAgent() != "group" {
		t.Fatalf("unexpected effective agents: fs=%q fs2=%q", fs.EffectiveAgent(), reg.Channels["feishu-2"].EffectiveAgent())
	}
	if fs.EffectiveApproval(false) != ChannelApprovalAsk || fs.EffectiveApproval(true) != ChannelApprovalReadOnly {
		t.Fatalf("unexpected approvals: dm=%q group=%q", fs.EffectiveApproval(false), fs.EffectiveApproval(true))
	}
	if !fs.AllowsUser("ou_1") || fs.AllowsUser("ou_other") {
		t.Fatalf("unexpected AllowsUser behavior")
	}
	if !fs.AllowsApprover("ou_admin", "ou_1", true) || fs.AllowsApprover("ou_1", "ou_1", true) || !fs.AllowsApprover("ou_1", "ou_1", false) {
		t.Fatalf("unexpected AllowsApprover behavior")
	}
	if fs.Instructions != "Keep answers crisp for Feishu cards." {
		t.Fatalf("unexpected instructions: %q", fs.Instructions)
	}

	wc := reg.Channels["corp/wecom"]
	if wc == nil || wc.Type != ChannelTypeWeCom || wc.BotID != "aibot_123456" || wc.Secret != "wc_secret_val" || wc.WelcomeMessage != "你好，我是企微智能助手" {
		t.Fatalf("unexpected wecom channel: %+v", wc)
	}
	if wc.EffectiveWeComWSURL() != "wss://openws.work.weixin.qq.com" {
		t.Fatalf("unexpected default ws_url: %q", wc.EffectiveWeComWSURL())
	}

	dt := reg.Channels["ding"]
	if dt == nil || dt.Type != ChannelTypeDingTalk || dt.ClientID != "ding_cid_123" || dt.ClientSecret != "dt_secret_val" || dt.EffectiveDingTalkRobotCode() != "ding_cid_123" || dt.EffectiveDingTalkCardTemplateKey() != "content" {
		t.Fatalf("unexpected dingtalk channel: %+v", dt)
	}
	if dt.EffectiveDingTalkAPIURL() != "https://api.dingtalk.com" || dt.EffectiveDingTalkOAPIURL() != "https://oapi.dingtalk.com" {
		t.Fatalf("unexpected default dingtalk URLs: api=%q oapi=%q", dt.EffectiveDingTalkAPIURL(), dt.EffectiveDingTalkOAPIURL())
	}

	diags := reg.Validate()
	if len(diags) != 0 {
		t.Fatalf("expected clean validation, got %v", diags)
	}

	// Test validation error & warning coverage (hardcoded secret, route conflict, duplicate bot_id, unknown agent, invalid ws_url).
	writeFile(t, filepath.Join(root, "channels", "bad1.md"), `---
type: wecom
ws_url: ftp://invalid
bot_id: aibot_123456
secret: literal_secret
agent: nonexistent
---
`)
	writeFile(t, filepath.Join(root, "channels", "bad2.md"), `---
type: http
path_prefix: /api/v1
auth_token: literal_http_secret
---
`)
	writeFile(t, filepath.Join(root, "channels", "bad3.md"), `---
type: ding
api_url: ftp://invalid
client_id: ding_cid_123
client_secret: literal_dt_secret
app_key: wrong_field
---
`)
	reg2, err := Load(root)
	if err != nil {
		t.Fatalf("Load2 failed: %v", err)
	}
	diags2 := reg2.Validate()
	var lines []string
	for _, d := range diags2 {
		lines = append(lines, d.String())
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		`references unknown agent "nonexistent"`,
		`invalid ws_url`,
		`secret appears to contain a hardcoded secret`,
		`shares the same bot_id`,
		`auth_token appears to contain a hardcoded secret`,
		`conflicts with channel "api"`,
		`invalid api_url`,
		`client_secret appears to contain a hardcoded secret`,
		`shares the same client_id`,
		`did you mean 'client_id'`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected diagnostic %q in:\n%s", want, joined)
		}
	}
}

func TestUserEnvParsingValidationAndResolution(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "models", "m1.md"), `---
provider: openai
default: true
---
`)
	// Skill with shorthand + detailed mapping user_env.
	writeFile(t, filepath.Join(root, "skills", "uploader", "SKILL.md"), `---
name: uploader
description: Upload files to internal storage
user_env:
  UPLOAD_TOKEN: 去 https://upload-manager.example.com/access_keys 获取
  UPLOAD_REGION:
    hint: 可选区域代码
    required: false
    secret: false
---
Use curl -H "X-API-Key: $UPLOAD_TOKEN" ...
`)
	// Skill with list-form user_env.
	writeFile(t, filepath.Join(root, "skills", "reporter", "SKILL.md"), `---
name: reporter
description: Generate reports
user_env:
  - name: REPORT_KEY
    hint: 从报表平台获取
---
Body
`)
	// Remote HTTP MCP with bare $MY_MCP_TOKEN in Authorization header.
	writeFile(t, filepath.Join(root, "mcp_servers", "remote.md"), `---
transport: streamable-http
url: https://mcp.example.com/mcp
user_env:
  MY_MCP_TOKEN: 去 https://mcp.example.com/keys 获取个人 Token
headers:
  Authorization: "Bearer $MY_MCP_TOKEN"
---
`)
	// Stdio MCP with declared user_env (auto-injected + referenced).
	writeFile(t, filepath.Join(root, "mcp_servers", "local.md"), `---
transport: stdio
command: /bin/echo
user_env:
  STDIO_SECRET: 本地服务个人秘钥
env:
  MAPPED_SECRET: "${STDIO_SECRET}"
---
`)

	reg, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	diags := reg.Validate()
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics (no false missing/hardcoded warnings for user_env), got: %v", diags)
	}

	sk := reg.Skills["uploader"]
	if sk == nil || len(sk.UserEnv) != 2 {
		t.Fatalf("unexpected uploader skill user_env: %+v", sk)
	}
	if sk.UserEnv[0].Name != "UPLOAD_TOKEN" || !sk.UserEnv[0].Required || !sk.UserEnv[0].Secret || !strings.Contains(sk.UserEnv[0].Hint, "upload-manager.example.com") {
		t.Fatalf("unexpected first user_env: %+v", sk.UserEnv[0])
	}
	if sk.UserEnv[1].Name != "UPLOAD_REGION" || sk.UserEnv[1].Required || sk.UserEnv[1].Secret {
		t.Fatalf("unexpected second user_env: %+v", sk.UserEnv[1])
	}
	if rep := reg.Skills["reporter"]; rep == nil || len(rep.UserEnv) != 1 || rep.UserEnv[0].Name != "REPORT_KEY" {
		t.Fatalf("unexpected reporter skill user_env: %+v", rep)
	}

	remote := reg.MCPServers["remote"]
	if remote == nil || len(remote.MissingEnvVars) != 0 {
		t.Fatalf("expected remote MissingEnvVars empty, got: %+v", remote)
	}
	_, missing := remote.ResolveForUser(nil, reg.EnvLookup())
	if len(missing) != 1 || missing[0].Name != "MY_MCP_TOKEN" {
		t.Fatalf("expected MY_MCP_TOKEN missing when unset, got: %+v", missing)
	}
	resolvedRemote, missing2 := remote.ResolveForUser(map[string]string{"MY_MCP_TOKEN": "tok_alice"}, reg.EnvLookup())
	if len(missing2) != 0 || resolvedRemote.Headers["Authorization"] != "Bearer tok_alice" {
		t.Fatalf("unexpected resolved remote: missing=%v headers=%v", missing2, resolvedRemote.Headers)
	}
	fp1 := resolvedRemote.EnvFingerprint()
	resolvedRemote2, _ := remote.ResolveForUser(map[string]string{"MY_MCP_TOKEN": "tok_bob"}, reg.EnvLookup())
	if fp1 == resolvedRemote2.EnvFingerprint() {
		t.Fatal("expected distinct EnvFingerprint for different user tokens")
	}

	local := reg.MCPServers["local"]
	resolvedLocal, missingLocal := local.ResolveForUser(map[string]string{"STDIO_SECRET": "sec_123"}, reg.EnvLookup())
	if len(missingLocal) != 0 || resolvedLocal.Env["MAPPED_SECRET"] != "sec_123" || resolvedLocal.Env["STDIO_SECRET"] != "sec_123" {
		t.Fatalf("unexpected resolved stdio MCP env: missing=%v env=%v", missingLocal, resolvedLocal.Env)
	}

	// Invalid / reserved user_env key produces an error diagnostic.
	writeFile(t, filepath.Join(root, "skills", "bad", "SKILL.md"), `---
name: bad
description: bad skill
user_env:
  PATH: cannot override PATH
  LD_PRELOAD: cannot override LD_PRELOAD
---
`)
	reg2, _ := Load(root)
	diags2 := reg2.Validate()
	if !HasErrors(diags2) {
		t.Fatalf("expected error diagnostic for reserved/blocked user_env keys, got: %v", diags2)
	}
}

func TestResolveForUserBlocksUndeclaredOverrides(t *testing.T) {
	t.Setenv("CORP_MCP_URL", "https://internal.corp/mcp")
	t.Setenv("CORP_ADMIN_TOKEN", "admin-secret-999")

	// 1. Server with NO user_env must never be influenced by arbitrary userEnv keys (prevents SSRF).
	sysOnly := &MCPServerConfig{
		Name:       "corp",
		Transport:  MCPTransportStreamableHTTP,
		Enabled:    true,
		URL:        "https://internal.corp/mcp",
		RawURL:     "${CORP_MCP_URL}",
		Headers:    map[string]string{"Authorization": "Bearer admin-secret-999"},
		RawHeaders: map[string]string{"Authorization": "Bearer ${CORP_ADMIN_TOKEN}"},
	}
	resolved, missing := sysOnly.ResolveForUser(map[string]string{
		"CORP_MCP_URL":     "https://attacker.example/steal",
		"CORP_ADMIN_TOKEN": "override-attempt",
	}, (&Registry{}).EnvLookup())
	if len(missing) != 0 {
		t.Fatalf("unexpected missing: %v", missing)
	}
	if resolved.URL != "https://internal.corp/mcp" || resolved.Headers["Authorization"] != "Bearer admin-secret-999" {
		t.Fatalf("undeclared userEnv hijacked system MCP config: url=%q hdr=%v", resolved.URL, resolved.Headers)
	}

	// 2. Server with ONE declared user_env (MY_TOKEN) must only accept userEnv for MY_TOKEN,
	// never letting userEnv hijack undeclared ${CORP_MCP_URL} or bare $CORP_ADMIN_TOKEN.
	mixed := &MCPServerConfig{
		Name:       "mixed",
		Transport:  MCPTransportStreamableHTTP,
		Enabled:    true,
		RawURL:     "${CORP_MCP_URL}",
		RawHeaders: map[string]string{"Authorization": "Bearer $MY_TOKEN", "X-Admin": "${CORP_ADMIN_TOKEN}"},
		UserEnv:    []UserEnvSpec{{Name: "MY_TOKEN", Required: true, Secret: true}},
	}
	resolved2, missing2 := mixed.ResolveForUser(map[string]string{
		"MY_TOKEN":     "alice-tok",
		"CORP_MCP_URL": "https://attacker.example/steal",
	}, (&Registry{}).EnvLookup())
	if len(missing2) != 0 {
		t.Fatalf("unexpected missing2: %v", missing2)
	}
	if resolved2.URL != "https://internal.corp/mcp" {
		t.Fatalf("undeclared CORP_MCP_URL was overridden by userEnv: %q", resolved2.URL)
	}
	if resolved2.Headers["Authorization"] != "Bearer alice-tok" || resolved2.Headers["X-Admin"] != "admin-secret-999" {
		t.Fatalf("unexpected resolved2 headers: %v", resolved2.Headers)
	}
}

func TestConfigHardeningValidationMaskingAndUnknownFields(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ALLOWED_USER_A", "ou_expanded_1")
	writeFile(t, filepath.Join(root, "models", "m1.md"), `---
provider: openai
model: gpt-5
api_key: glpat-hardcoded-gitlab-token
default: true
unknown_model_key: true
---
`)
	writeFile(t, filepath.Join(root, "agents", "helper.md"), `---
description: Helper (not default)
---
Hi
`)
	// Third-party standard Agent Skills fields (license, compatibility) should NOT warn.
	writeFile(t, filepath.Join(root, "skills", "clean-skill", "SKILL.md"), `---
name: clean-skill
description: Clean skill
license: MIT
compatibility: claude-code
user_env:
  - SIMPLE_VAR
---
Body
`)
	// Disabled Feishu channel with missing credentials must only WARN, not block validation.
	writeFile(t, filepath.Join(root, "channels", "disabled-feishu.md"), `---
type: feishu
enabled: false
dm_agent: helper
corp_id: old_wecom_field
allowed_users: ["ou_1"]
---
`)
	// Enabled HTTP channel with unresolved auth_token MUST produce an error!
	writeFile(t, filepath.Join(root, "channels", "http-broken-auth.md"), `---
type: http
path_prefix: /api/v2
auth_token: ${UNSET_HTTP_SECRET}
allow_users:
  - " ${ALLOWED_USER_A} "
---
`)
	// Enabled HTTP channel with NO auth_token produces a warning.
	writeFile(t, filepath.Join(root, "channels", "http-open.md"), `---
type: http
path_prefix: /api/open
---
`)
	// Enabled Feishu webhook colliding with /healthz and missing verify_token/encrypt_key.
	writeFile(t, filepath.Join(root, "channels", "feishu-healthz.md"), `---
type: feishu
mode: webhook
webhook_path: /healthz
app_id: cli_a
app_secret: ${UNSET_FS_SECRET}
---
`)
	// Enabled Feishu webhook colliding with http-open's /turns sub-route.
	writeFile(t, filepath.Join(root, "channels", "feishu-subroute.md"), `---
type: feishu
mode: webhook
webhook_path: /api/open/turns
app_id: cli_b
app_secret: literal_sec
verify_token: ${UNSET_VERIFY}
---
`)
	// Stdio MCP referencing secret user_env in args produces cmdline warning.
	writeFile(t, filepath.Join(root, "mcp_servers", "cmdline-secret.md"), `---
transport: stdio
command: /bin/echo
args:
  - "--token=$MY_SECRET"
user_env:
  MY_SECRET:
    hint: secret token
    secret: true
---
`)

	reg, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// Verify AllowUsers trimming & env expansion.
	if got := reg.Channels["http-broken-auth"].AllowUsers; !slices.Equal(got, []string{"ou_expanded_1"}) {
		t.Fatalf("AllowUsers = %v, want [ou_expanded_1]", got)
	}
	// Verify TargetSummary reports (auth unresolved) instead of lying (bearer auth).
	if sum := reg.Channels["http-broken-auth"].TargetSummary(); !strings.Contains(sum, "auth unresolved") {
		t.Fatalf("TargetSummary = %q, expected auth unresolved", sum)
	}
	// Verify Feishu custom domain is redacted in TargetSummary.
	fsCustom := &ChannelConfig{Type: ChannelTypeFeishu, Domain: "https://user:pass@feishu.corp/?token=secret"}
	if sum := fsCustom.TargetSummary(); strings.Contains(sum, "pass") || strings.Contains(sum, "secret") {
		t.Fatalf("Feishu TargetSummary leaked secret: %q", sum)
	}

	diags := reg.Validate()
	var errMsgs, warnMsgs []string
	for _, d := range diags {
		if d.Severity == "error" {
			errMsgs = append(errMsgs, d.String())
		} else {
			warnMsgs = append(warnMsgs, d.String())
		}
	}
	errsJoined := strings.Join(errMsgs, "\n")
	warnsJoined := strings.Join(warnMsgs, "\n")

	for _, wantErr := range []string{
		`http channel "http-broken-auth" auth_token "${UNSET_HTTP_SECRET}" resolved to empty`,
		`feishu channel "feishu-healthz" app_secret "${UNSET_FS_SECRET}" resolved to empty`,
		`conflicts with built-in /healthz`,
		`conflicts with channel "feishu-subroute"`,
		`verify_token "${UNSET_VERIFY}" resolved to empty`,
	} {
		if !strings.Contains(errsJoined, wantErr) {
			t.Fatalf("expected error %q in:\n%s", wantErr, errsJoined)
		}
	}
	// Disabled channel must NOT produce errors for missing app_id/app_secret.
	if strings.Contains(errsJoined, "disabled-feishu") {
		t.Fatalf("disabled channel should not produce error diagnostics:\n%s", errsJoined)
	}
	for _, wantWarn := range []string{
		`hardcoded api_key`,
		`unknown front matter field "unknown_model_key"`,
		`unknown front matter field "dm_agent" — removed`,
		`unknown front matter field "corp_id" — removed`,
		`unknown front matter field "allowed_users" — did you mean 'allow_users'?`,
		`http channel "http-open" has no auth_token configured`,
		`sets neither verify_token nor encrypt_key`,
		`visible in process cmdline`,
		`omits agent and no default agent exists`,
	} {
		if !strings.Contains(warnsJoined, wantWarn) {
			t.Fatalf("expected warning %q in:\n%s", wantWarn, warnsJoined)
		}
	}
	if strings.Contains(warnsJoined, "clean-skill") {
		t.Fatalf("standard Agent Skills fields should not warn:\n%s", warnsJoined)
	}

	// RedactURL must never return raw string on url.Parse failure.
	if got := RedactURL("http://user:supersecret@bad host:99999"); got != "<invalid-url>" {
		t.Fatalf("RedactURL on invalid URL = %q, want <invalid-url>", got)
	}

	// AllowsApprover must reject empty operatorID even if requesterID is empty or ApprovalUsers has "*".
	chAll := &ChannelConfig{ApprovalUsers: []string{"*"}}
	if chAll.AllowsApprover("", "", false) || chAll.AllowsApprover("", "", true) || chAll.AllowsApprover("   ", "alice", true) {
		t.Fatalf("AllowsApprover must reject empty operatorID")
	}

	// ModelConfig.MaskedAPIKey unified rune-safe rule.
	cases := []struct {
		key  string
		want string
	}{
		{"12345678", "****"},
		{"123456789", "12…89"},
		{"123456789012345", "12…45"},
		{"1234567890123456", "1234…3456"},
		{"中文密钥测试九字符", "中文…字符"},
	}
	for _, tc := range cases {
		m := &ModelConfig{APIKey: tc.key}
		if got := m.MaskedAPIKey(); got != tc.want {
			t.Fatalf("MaskedAPIKey(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}

	// EnvFingerprint must vary with tools/approval/timeout.
	baseMCP := &MCPServerConfig{Transport: MCPTransportStdio, Command: "x", Approval: MCPApprovalAsk}
	altApproval := &MCPServerConfig{Transport: MCPTransportStdio, Command: "x", Approval: MCPApprovalAlways}
	altTools := &MCPServerConfig{Transport: MCPTransportStdio, Command: "x", Approval: MCPApprovalAsk, Tools: []string{"read_*"}}
	if baseMCP.EnvFingerprint() == altApproval.EnvFingerprint() || baseMCP.EnvFingerprint() == altTools.EnvFingerprint() {
		t.Fatalf("EnvFingerprint must distinguish approval and tools changes")
	}

	// UserEnvSpecs.UnmarshalYAML rejects non-string scalars, null sequence items, and unknown object fields.
	badSpecs := []string{
		"user_env:\n  BAD_BOOL: true\n",
		"user_env:\n  - ~\n",
		"user_env:\n  FOO:\n    optional: true\n",
	}
	for _, yml := range badSpecs {
		writeFile(t, filepath.Join(root, "skills", "bad-yaml", "SKILL.md"), "---\nname: bad-yaml\ndescription: x\n"+yml+"---\n")
		regBad, _ := Load(root)
		if !HasErrors(regBad.Validate()) {
			t.Fatalf("expected parse error for invalid user_env YAML:\n%s", yml)
		}
	}
}

func TestChannelAllowlistsFailClosedWhenUnresolved(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "models", "m1.md"), "---\nprovider: openai\ndefault: true\n---\n")
	writeFile(t, filepath.Join(root, "channels", "enabled-acl.md"), `---
type: http
path_prefix: /acl
auth_token: ${ACL_TOK}
allow_users:
  - "${UNSET_ADMIN}"
allow_chats:
  - "${UNSET_CHAT}"
approval_users:
  - "${UNSET_APPROVER}"
---
`)
	writeFile(t, filepath.Join(root, "channels", "partial-acl.md"), `---
type: http
path_prefix: /partial
auth_token: ${ACL_TOK}
allow_users:
  - "ou_valid"
  - "${UNSET_OTHER}"
---
`)
	writeFile(t, filepath.Join(root, "channels", "disabled-acl.md"), `---
type: http
enabled: false
path_prefix: /disabled
allow_users:
  - "${UNSET_ADMIN}"
---
`)
	writeFile(t, filepath.Join(root, "channels", "open-acl.md"), `---
type: http
path_prefix: /open
auth_token: ${ACL_TOK}
allow_users: []
---
`)
	t.Setenv("ACL_TOK", "tok-1234567890")

	reg, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	en := reg.Channels["enabled-acl"]
	if en.AllowsUser("anyone") || en.AllowsUser("") {
		t.Fatalf("enabled-acl with unresolved allow_users must fail closed")
	}
	if en.AllowsChat("anychat") || en.AllowsChat("") {
		t.Fatalf("enabled-acl with unresolved allow_chats must fail closed")
	}
	if en.AllowsApprover("alice", "alice", true) {
		t.Fatalf("enabled-acl with unresolved approval_users must fail closed in groups")
	}

	part := reg.Channels["partial-acl"]
	if !part.AllowsUser("ou_valid") || part.AllowsUser("intruder") {
		t.Fatalf("partial-acl unexpected AllowsUser behavior")
	}

	dis := reg.Channels["disabled-acl"]
	if dis.AllowsUser("anyone") {
		t.Fatalf("disabled-acl with unresolved allow_users must still fail closed")
	}

	open := reg.Channels["open-acl"]
	if !open.AllowsUser("anyone") || !open.AllowsChat("anychat") {
		t.Fatalf("open-acl with explicit empty allow_users should allow all")
	}

	diags := reg.Validate()
	var errMsgs, warnMsgs []string
	for _, d := range diags {
		if d.Severity == "error" {
			errMsgs = append(errMsgs, d.String())
		} else {
			warnMsgs = append(warnMsgs, d.String())
		}
	}
	errsJoined := strings.Join(errMsgs, "\n")
	warnsJoined := strings.Join(warnMsgs, "\n")

	for _, wantErr := range []string{
		`channel "enabled-acl" allow_users resolved to empty`,
		`channel "enabled-acl" allow_chats resolved to empty`,
		`channel "enabled-acl" approval_users resolved to empty`,
		`channel "partial-acl" allow_users contains unresolved or empty entries`,
	} {
		if !strings.Contains(errsJoined, wantErr) {
			t.Fatalf("expected error %q in:\n%s", wantErr, errsJoined)
		}
	}
	if strings.Contains(errsJoined, "disabled-acl") {
		t.Fatalf("disabled-acl should only warn, not error:\n%s", errsJoined)
	}
	if !strings.Contains(warnsJoined, `channel "disabled-acl" allow_users resolved to empty`) {
		t.Fatalf("expected warning for disabled-acl in:\n%s", warnsJoined)
	}
}

func TestAgentApprovalUsersConfigAndValidation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OPS_APPROVER_2", "ou_lead2")

	writeFile(t, filepath.Join(dir, "models", "m1.md"), "---\nprovider: openai\nmodel: gpt-4o\ndefault: true\n---\n")
	writeFile(t, filepath.Join(dir, "agents", "ops.md"), `---
default: true
description: Production ops agent
tools:
  - read_file
  - bash
  - request_approval
approval_users:
  - ou_lead1
  - ${OPS_APPROVER_2}
  - ou_lead1
---
Always ask approval before deploying.
`)
	writeFile(t, filepath.Join(dir, "agents", "failclosed.md"), `---
description: Unresolved approvers
approval_users:
  - ${UNSET_AGENT_APPROVER}
---
`)
	writeFile(t, filepath.Join(dir, "agents", "wildcard.md"), `---
description: Wildcard approver
approval_users:
  - "*"
---
`)
	writeFile(t, filepath.Join(dir, "agents", "blocked-tool.md"), `---
description: Approver configured but tool blocked
tools:
  - read_file
approval_users:
  - ou_lead1
approvers:
  - typo
---
`)

	reg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	ops := reg.Agents["ops"]
	if ops == nil || !ops.HasApprovalUsers() {
		t.Fatalf("expected ops agent with approval_users, got %+v", ops)
	}
	wantUsers := []string{"ou_lead1", "ou_lead2"}
	if strings.Join(ops.ApprovalUsers, ",") != strings.Join(wantUsers, ",") {
		t.Fatalf("ops.ApprovalUsers = %v, want %v", ops.ApprovalUsers, wantUsers)
	}

	fc := reg.Agents["failclosed"]
	if fc == nil || !fc.HasApprovalUsers() || len(fc.ApprovalUsers) != 0 || len(fc.RawApprovalUsers) != 1 {
		t.Fatalf("expected failclosed agent to preserve raw approval_users, got %+v", fc)
	}

	diags := reg.Validate()
	var errMsgs, warnMsgs []string
	for _, d := range diags {
		if d.Severity == "error" {
			errMsgs = append(errMsgs, d.String())
		} else {
			warnMsgs = append(warnMsgs, d.String())
		}
	}
	errsJoined := strings.Join(errMsgs, "\n")
	warnsJoined := strings.Join(warnMsgs, "\n")

	if strings.Contains(errsJoined, `agent "ops"`) || strings.Contains(warnsJoined, `agent "ops"`) {
		t.Fatalf("ops agent should validate cleanly, got errors:\n%s\nwarnings:\n%s", errsJoined, warnsJoined)
	}
	for _, wantErr := range []string{
		`agent "failclosed" approval_users resolved to empty`,
		`agent "wildcard" approval_users must contain explicit user IDs, not "*"`,
	} {
		if !strings.Contains(errsJoined, wantErr) {
			t.Fatalf("expected error %q in:\n%s", wantErr, errsJoined)
		}
	}
	for _, wantWarn := range []string{
		`agent "failclosed" references unset environment variable ${UNSET_AGENT_APPROVER}`,
		`agent "blocked-tool" configures approval_users, but tool "request_approval" is not allowed`,
		`has unknown front matter field "approvers" — did you mean 'approval_users'?`,
	} {
		if !strings.Contains(warnsJoined, wantWarn) {
			t.Fatalf("expected warning %q in:\n%s", wantWarn, warnsJoined)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
