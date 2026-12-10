//go:build linux

package sandbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

// TestLinuxMultiUIDAdversarialIsolation exercises real Linux kernel UID/GID
// enforcement, directory permission hardening, bash env scrubbing, umask 0077,
// and os.OpenRoot symlink defense inside a root Linux environment (such as Docker).
func TestLinuxMultiUIDAdversarialIsolation(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires Linux root (euid=0); run inside Docker container")
	}

	// Create root directly under /tmp with 0755 so non-root UIDs can reach it.
	base, err := os.MkdirTemp("/tmp", "weft-linux-iso-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}

	rootDir := filepath.Join(base, "weft")
	publicSkillDir := filepath.Join(rootDir, "skills", "public-skill")
	hiddenSkillDir := filepath.Join(rootDir, "skills", "hidden-skill")
	for _, d := range []string{
		filepath.Join(rootDir, "models"),
		filepath.Join(rootDir, "agents"),
		filepath.Join(publicSkillDir, "scripts"),
		hiddenSkillDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Plant sensitive host/config secrets and skill scripts.
	if err := os.WriteFile(filepath.Join(rootDir, ".env"), []byte("ANTHROPIC_API_KEY=sk-ant-host-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "models", "default.md"), []byte("---\nprovider: anthropic\napi_key: ${ANTHROPIC_API_KEY}\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "agents", "default.md"), []byte("---\ndescription: default\n---\nSecret prompt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publicSkillDir, "SKILL.md"), []byte("---\nname: public-skill\ndescription: public\n---\nUse scripts/hello.sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publicSkillDir, "scripts", "hello.sh"), []byte("#!/bin/sh\necho SKILL_OK\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hiddenSkillDir, "SKILL.md"), []byte("---\nname: hidden-skill\ndescription: hidden\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Inject both LLM secrets (must be scrubbed) and skill service credentials (allowlisted via WEFT_BASH_ENV_PASS).
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-env-secret")
	t.Setenv("SKILL_SVC_TOKEN", "svc-token-ok-99")
	t.Setenv("WEFT_BASH_ENV_PASS", "SKILL_SVC_*")

	// Resolve and isolate Alice and Bob in strict mode.
	aliceCtx, err := session.ResolveUserContext(rootDir, "alice")
	if err != nil {
		t.Fatalf("ResolveUserContext(alice): %v", err)
	}
	bobCtx, err := session.ResolveUserContext(rootDir, "bob")
	if err != nil {
		t.Fatalf("ResolveUserContext(bob): %v", err)
	}

	// Pre-populate a root-owned file in Bob's workspace before PrepareUser to verify safe adoption,
	// plus per-user env.json, data/channels state, and a pre-existing un-prepared user "charlie"
	// with loose host permissions (0755/0644) to verify HardenRoot sweeps existing data/users/*.
	bobSecretPath := filepath.Join(bobCtx.WorkspaceDir, "secret.txt")
	if err := os.WriteFile(bobSecretPath, []byte("BOB_CONFIDENTIAL_42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := session.SetUserEnv(aliceCtx.UserDir, "ALICE_PRIVATE_TOKEN", "alice-env-json-secret"); err != nil {
		t.Fatal(err)
	}
	if err := session.SetUserEnv(bobCtx.UserDir, "BOB_PRIVATE_TOKEN", "bob-env-json-secret"); err != nil {
		t.Fatal(err)
	}
	channelsDataPath := filepath.Join(rootDir, "data", "channels", "feishu", "threads.json")
	if err := os.MkdirAll(filepath.Dir(channelsDataPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(channelsDataPath, []byte(`{"secret":"chan"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	charlieDir := filepath.Join(rootDir, "data", "users", "charlie")
	charlieEnvPath := filepath.Join(charlieDir, "env.json")
	if err := os.MkdirAll(filepath.Join(charlieDir, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(charlieDir, 0o755)
	if err := os.WriteFile(charlieEnvPath, []byte(`{"vars":{"CHARLIE_TOK":"charlie-secret"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	aliceIso, err := sandbox.PrepareUser(rootDir, aliceCtx, sandbox.ModeStrict)
	if err != nil {
		t.Fatalf("PrepareUser(alice, strict): %v", err)
	}
	bobIso, err := sandbox.PrepareUser(rootDir, bobCtx, sandbox.ModeStrict)
	if err != nil {
		t.Fatalf("PrepareUser(bob, strict): %v", err)
	}

	if !aliceIso.Active || !bobIso.Active {
		t.Fatalf("expected both users to have Active multi-UID isolation")
	}
	if aliceIso.Cred.UID == bobIso.Cred.UID || aliceIso.Cred.UID < sandbox.BaseUID || bobIso.Cred.UID < sandbox.BaseUID {
		t.Fatalf("expected distinct non-root UIDs >= %d, got alice=%d bob=%d", sandbox.BaseUID, aliceIso.Cred.UID, bobIso.Cred.UID)
	}

	// Create a real persisted session for Alice so sessions/ has a concrete log file.
	store := session.NewStore(rootDir)
	aliceSess, err := store.Create(aliceCtx, session.Meta{Agent: "default", Model: "default"})
	if err != nil {
		t.Fatalf("create alice session: %v", err)
	}

	aliceSkills := map[string]*config.SkillConfig{
		"public-skill": {Name: "public-skill", BaseDir: publicSkillDir},
	}
	aliceFS, err := sandbox.OpenFS(aliceCtx.WorkspaceDir, aliceSkills, aliceIso.Cred)
	if err != nil {
		t.Fatalf("OpenFS(alice): %v", err)
	}
	defer aliceFS.Close()

	bobFS, err := sandbox.OpenFS(bobCtx.WorkspaceDir, nil, bobIso.Cred)
	if err != nil {
		t.Fatalf("OpenFS(bob): %v", err)
	}
	defer bobFS.Close()

	aliceEctx := &tools.ExecContext{
		User:      "alice",
		WorkDir:   aliceCtx.WorkspaceDir,
		Skills:    aliceSkills,
		Sandbox:   aliceFS,
		Isolation: aliceIso,
	}
	bobEctx := &tools.ExecContext{
		User:      "bob",
		WorkDir:   bobCtx.WorkspaceDir,
		Sandbox:   bobFS,
		Isolation: bobIso,
	}

	runBash := func(ectx *tools.ExecContext, command string) tools.Result {
		t.Helper()
		b := &tools.BashTool{}
		args, _ := json.Marshal(map[string]any{"command": command})
		res, err := b.Execute(context.Background(), ectx, args)
		if err != nil {
			t.Fatalf("bash %q returned fatal err: %v", command, err)
		}
		return res
	}

	// 1. Verify Alice's bash runs under her dedicated non-root UID/GID with zero capabilities.
	res := runBash(aliceEctx, "id -u && id -g && id -G && grep '^CapEff:' /proc/self/status")
	if res.IsError {
		t.Fatalf("id/caps check failed: %s", res.Parts[0].Text)
	}
	uidStr := strconv.FormatUint(uint64(aliceIso.Cred.UID), 10)
	out := res.Parts[0].Text
	if !strings.Contains(out, uidStr+"\n"+uidStr+"\n"+uidStr) {
		t.Fatalf("unexpected id output for alice (want %s): %q", uidStr, out)
	}
	if !strings.Contains(out, "CapEff:\t0000000000000000") {
		t.Fatalf("expected zero CapEff in user bash process, got:\n%s", out)
	}

	// 2. Verify Alice CANNOT read Bob's workspace, even if Bob foolishly runs `chmod -R 777 .`!
	if r := runBash(bobEctx, "chmod 777 . secret.txt"); r.IsError {
		t.Fatalf("bob chmod failed: %s", r.Parts[0].Text)
	}
	if r := runBash(aliceEctx, fmt.Sprintf("cat %q", bobSecretPath)); !r.IsError || strings.Contains(r.Parts[0].Text, "BOB_CONFIDENTIAL_42") {
		t.Fatalf("SECURITY BREACH: alice read bob's workspace after chmod 777! res=%+v", r)
	}

	// 3. Verify Alice CANNOT enumerate users, read .env, models, agents, .uidmap.json, sessions, or parent /proc/environ.
	blockedCommands := []struct {
		name string
		cmd  string
	}{
		{"list users dir", fmt.Sprintf("ls %q", filepath.Join(rootDir, "data", "users"))},
		{"list root dir", fmt.Sprintf("ls %q", rootDir)},
		{"read .env", fmt.Sprintf("cat %q", filepath.Join(rootDir, ".env"))},
		{"read models", fmt.Sprintf("cat %q", filepath.Join(rootDir, "models", "default.md"))},
		{"read agents", fmt.Sprintf("cat %q", filepath.Join(rootDir, "agents", "default.md"))},
		{"read uidmap", fmt.Sprintf("cat %q", sandbox.UIDMapPath(rootDir))},
		{"read own session log", fmt.Sprintf("cat %q", aliceSess.LogPath())},
		{"read own env.json", fmt.Sprintf("cat %q", session.UserEnvPath(aliceCtx.UserDir))},
		{"read bob env.json", fmt.Sprintf("cat %q", session.UserEnvPath(bobCtx.UserDir))},
		{"read un-prepared charlie env.json", fmt.Sprintf("cat %q", charlieEnvPath)},
		{"read data/channels state", fmt.Sprintf("cat %q", channelsDataPath)},
		{"read weft parent /proc/environ", fmt.Sprintf("cat /proc/%d/environ", os.Getpid())},
		{"list skills dir", fmt.Sprintf("ls %q", filepath.Join(rootDir, "skills"))},
		{"modify public skill", fmt.Sprintf("echo pwn >> %q", filepath.Join(publicSkillDir, "SKILL.md"))},
	}
	for _, tc := range blockedCommands {
		r := runBash(aliceEctx, tc.cmd)
		if !r.IsError {
			t.Fatalf("SECURITY BREACH [%s]: command %q succeeded unexpectedly:\n%s", tc.name, tc.cmd, r.Parts[0].Text)
		}
	}

	// 4. Verify container secret env vars are scrubbed while WEFT_BASH_ENV_PASS skill vars pass through.
	envRes := runBash(aliceEctx, "env")
	if envRes.IsError {
		t.Fatalf("env failed: %s", envRes.Parts[0].Text)
	}
	for _, secret := range []string{"sk-ant-env-secret", "sk-openai-env-secret", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "WEFT_BASH_ENV_PASS"} {
		if strings.Contains(envRes.Parts[0].Text, secret) {
			t.Fatalf("SECURITY BREACH: bash env leaked %q:\n%s", secret, envRes.Parts[0].Text)
		}
	}
	if !strings.Contains(envRes.Parts[0].Text, "SKILL_SVC_TOKEN=svc-token-ok-99") {
		t.Fatalf("expected allowlisted SKILL_SVC_TOKEN in user bash env:\n%s", envRes.Parts[0].Text)
	}

	// 5. Verify Alice CAN read and execute her permitted skill script.
	skillRes := runBash(aliceEctx, fmt.Sprintf("%q", filepath.Join(publicSkillDir, "scripts", "hello.sh")))
	if skillRes.IsError || !strings.Contains(skillRes.Parts[0].Text, "SKILL_OK") {
		t.Fatalf("expected alice to execute permitted skill script, got %+v", skillRes)
	}

	// 6. Verify umask 0077 prevents cross-user leaks even via shared /tmp.
	tmpProbe := filepath.Join("/tmp", fmt.Sprintf("alice-umask-probe-%d", os.Getpid()))
	t.Cleanup(func() { _ = os.Remove(tmpProbe) })
	if r := runBash(aliceEctx, fmt.Sprintf("echo ALICE_TMP_SECRET > %q", tmpProbe)); r.IsError {
		t.Fatalf("alice write /tmp probe failed: %s", r.Parts[0].Text)
	}
	if r := runBash(bobEctx, fmt.Sprintf("cat %q", tmpProbe)); !r.IsError || strings.Contains(r.Parts[0].Text, "ALICE_TMP_SECRET") {
		t.Fatalf("SECURITY BREACH: bob read alice's /tmp file! res=%+v", r)
	}

	// 7. Verify write_file creates files owned by Alice's UID so Alice's bash can edit/delete them,
	//    while Bob's bash still cannot touch them.
	wf := &tools.WriteFileTool{}
	wArgs, _ := json.Marshal(map[string]any{"path": "nested/app.txt", "content": "v1\n"})
	if wRes, err := wf.Execute(context.Background(), aliceEctx, wArgs); err != nil || wRes.IsError {
		t.Fatalf("write_file failed: err=%v res=%+v", err, wRes)
	}
	appPath := filepath.Join(aliceCtx.WorkspaceDir, "nested", "app.txt")
	fi, err := os.Stat(appPath)
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != aliceIso.Cred.UID || st.Gid != aliceIso.Cred.GID {
		t.Fatalf("expected write_file owner %d:%d, got %+v", aliceIso.Cred.UID, aliceIso.Cred.GID, fi.Sys())
	}
	if r := runBash(aliceEctx, "echo v2 >> nested/app.txt && cat nested/app.txt && rm nested/app.txt"); r.IsError || !strings.Contains(r.Parts[0].Text, "v2") {
		t.Fatalf("alice bash could not modify/delete write_file output: %+v", r)
	}

	// 8. Verify symlink attacks planted by Alice via bash are blocked by Go built-in tools (os.OpenRoot)
	//    AND cannot trick PrepareUser into chowning Bob's files.
	if r := runBash(aliceEctx, fmt.Sprintf("ln -s %q steal.txt && ln -s %q steal_dir", bobSecretPath, bobCtx.WorkspaceDir)); r.IsError {
		t.Fatalf("alice symlink setup failed: %s", r.Parts[0].Text)
	}
	rf := &tools.ReadFileTool{}
	rArgs, _ := json.Marshal(map[string]any{"path": "steal.txt"})
	if rRes, err := rf.Execute(context.Background(), aliceEctx, rArgs); err != nil || !rRes.IsError {
		t.Fatalf("SECURITY BREACH: read_file followed symlink to bob's workspace! err=%v res=%+v", err, rRes)
	}
	gt := &tools.GrepTool{}
	gArgs, _ := json.Marshal(map[string]any{"pattern": "BOB_CONFIDENTIAL"})
	if gRes, err := gt.Execute(context.Background(), aliceEctx, gArgs); err != nil || !strings.Contains(gRes.Parts[0].Text, "No matches found") || strings.Contains(gRes.Parts[0].Text, "BOB_CONFIDENTIAL_42") {
		t.Fatalf("SECURITY BREACH: grep leaked bob's secret via symlink! err=%v res=%+v", err, gRes)
	}
	if _, err := sandbox.PrepareUser(rootDir, aliceCtx, sandbox.ModeStrict); err != nil {
		t.Fatalf("re-running PrepareUser(alice) failed: %v", err)
	}
	bobInfo, err := os.Stat(bobSecretPath)
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := bobInfo.Sys().(*syscall.Stat_t); !ok || st.Uid != bobIso.Cred.UID {
		t.Fatalf("SECURITY BREACH: PrepareUser(alice) changed owner of bob's file via symlink! got uid=%d want=%d", st.Uid, bobIso.Cred.UID)
	}
}
