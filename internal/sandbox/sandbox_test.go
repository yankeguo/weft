package sandbox

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/session"
)

func TestParseMode(t *testing.T) {
	cases := map[string]Mode{
		"":          ModeAuto,
		"auto":      ModeAuto,
		"AUTO":      ModeAuto,
		"strict":    ModeStrict,
		"uid":       ModeStrict,
		"off":       ModeOff,
		"none":      ModeOff,
		"workspace": ModeOff,
	}
	for in, want := range cases {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Fatalf("ParseMode(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	if _, err := ParseMode("bogus"); err == nil {
		t.Fatalf("expected error for invalid isolation mode")
	}
}

func TestAllocateUIDConcurrencyAndPersistence(t *testing.T) {
	root := t.TempDir()

	const numUsers = 20
	results := make([]uint32, numUsers)
	errs := make([]error, numUsers)

	var wg sync.WaitGroup
	for i := range numUsers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			user := fmt.Sprintf("user_%02d", idx)
			results[idx], errs[idx] = AllocateUID(root, user)
		}(i)
	}
	wg.Wait()

	seen := make(map[uint32]bool)
	for i := range numUsers {
		if errs[i] != nil {
			t.Fatalf("AllocateUID(user_%02d) failed: %v", i, errs[i])
		}
		uid := results[i]
		if uid < BaseUID || uid > MaxUID {
			t.Fatalf("UID %d out of range [%d..%d]", uid, BaseUID, MaxUID)
		}
		if seen[uid] {
			t.Fatalf("duplicate UID %d allocated under concurrency", uid)
		}
		seen[uid] = true

		// Idempotent repeat call returns the exact same UID.
		again, err := AllocateUID(root, fmt.Sprintf("user_%02d", i))
		if err != nil || again != uid {
			t.Fatalf("repeat AllocateUID mismatch: got (%d, %v), want (%d, nil)", again, err, uid)
		}

		looked, ok, err := LookupUID(root, fmt.Sprintf("user_%02d", i))
		if err != nil || !ok || looked != uid {
			t.Fatalf("LookupUID mismatch: got (%d, %v, %v), want (%d, true, nil)", looked, ok, err, uid)
		}
	}

	wantPath := filepath.Join(root, "data", "users", ".uidmap.json")
	if UIDMapPath(root) != wantPath {
		t.Fatalf("UIDMapPath = %q, want %q", UIDMapPath(root), wantPath)
	}
	info, err := os.Stat(UIDMapPath(root))
	if err != nil {
		t.Fatalf("stat uidmap: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("uidmap permissions = %o, want 0600", perm)
	}
	// Ensure .uidmap.json / .uidmap.lock in data/users/ are never listed as users.
	if listed, err := session.NewStore(root).ListUsers(); err != nil || len(listed) != 0 {
		t.Fatalf("expected ListUsers to ignore .uidmap dotfiles, got (%v, %v)", listed, err)
	}
}

func TestBuildBashEnvScrubsSecrets(t *testing.T) {
	root := t.TempDir()
	dotEnv := strings.Join([]string{
		"DEEPSEEK_API_KEY=dotenv-llm-secret",
		"JIRA_URL=https://jira.example.com",
		"JIRA_TOKEN=dotenv-jira-token",
		"GITHUB_TOKEN=dotenv-gh-token",
		"HOME=/evil/home",
		"WEFT_INTERNAL=must-not-pass",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte(dotEnv), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-secret")
	t.Setenv("WEFT_APPROVAL", "auto")
	t.Setenv("SUPER_SECRET_TOKEN", "top-secret")
	t.Setenv("GITHUB_TOKEN", "os-gh-token-wins")
	t.Setenv("WEFT_BASH_ENV_PASS", "GITHUB_TOKEN, JIRA_*, HOME, WEFT_*")

	iso := &UserIsolation{
		User:    "alice",
		RootDir: root,
		WorkDir: "/weft/data/users/alice/workspace",
		HomeDir: "/weft/data/users/alice/home",
		TmpDir:  "/weft/data/users/alice/tmp",
		Active:  true,
	}

	env := BuildBashEnv(iso, iso.WorkDir)
	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			envMap[k] = v
		}
	}

	for _, forbidden := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "DEEPSEEK_API_KEY", "WEFT_APPROVAL", "WEFT_INTERNAL", "SUPER_SECRET_TOKEN", "WEFT_BASH_ENV_PASS"} {
		if _, leaked := envMap[forbidden]; leaked {
			t.Fatalf("secret/internal env var %s leaked into bash env", forbidden)
		}
	}
	// Reserved sandbox keys cannot be overridden even if listed in WEFT_BASH_ENV_PASS.
	if envMap["HOME"] != iso.HomeDir {
		t.Fatalf("HOME = %q, want %q", envMap["HOME"], iso.HomeDir)
	}
	if envMap["TMPDIR"] != iso.TmpDir {
		t.Fatalf("TMPDIR = %q, want %q", envMap["TMPDIR"], iso.TmpDir)
	}
	if envMap["USER"] != "alice" {
		t.Fatalf("USER = %q, want alice", envMap["USER"])
	}
	// OS env overrides .env for GITHUB_TOKEN.
	if envMap["GITHUB_TOKEN"] != "os-gh-token-wins" {
		t.Fatalf("GITHUB_TOKEN = %q, want os-gh-token-wins", envMap["GITHUB_TOKEN"])
	}
	// Glob pattern JIRA_* passes matching vars from .env.
	if envMap["JIRA_URL"] != "https://jira.example.com" || envMap["JIRA_TOKEN"] != "dotenv-jira-token" {
		t.Fatalf("expected JIRA_* from .env, got url=%q token=%q", envMap["JIRA_URL"], envMap["JIRA_TOKEN"])
	}

	// Verify WEFT_BASH_ENV_PASS itself can also be configured in .env when unset in OS env.
	t.Setenv("WEFT_BASH_ENV_PASS", "")
	_ = os.Unsetenv("WEFT_BASH_ENV_PASS")
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte(dotEnv+"WEFT_BASH_ENV_PASS=JIRA_*\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec, keys, vals := ResolveBashEnvPass(root)
	if spec != "JIRA_*" || len(keys) != 2 || vals["JIRA_TOKEN"] != "dotenv-jira-token" {
		t.Fatalf("unexpected ResolveBashEnvPass from .env: spec=%q keys=%v vals=%v", spec, keys, vals)
	}
}

func TestInactiveUIDIsolationPreservesHostHomeAndTmp(t *testing.T) {
	root := t.TempDir()
	uctx, err := session.ResolveUserContext(root, "cli")
	if err != nil {
		t.Fatalf("ResolveUserContext: %v", err)
	}

	iso, err := PrepareUser(root, uctx, ModeOff)
	if err != nil {
		t.Fatalf("PrepareUser(ModeOff): %v", err)
	}
	if iso.Active {
		t.Fatalf("expected Active=false in ModeOff")
	}
	if iso.HomeDir != "" || iso.TmpDir != "" {
		t.Fatalf("expected empty HomeDir/TmpDir when UID isolation is inactive, got HomeDir=%q TmpDir=%q", iso.HomeDir, iso.TmpDir)
	}
	for _, unexpected := range []string{filepath.Join(uctx.UserDir, "home"), filepath.Join(uctx.UserDir, "tmp")} {
		if _, err := os.Stat(unexpected); !os.IsNotExist(err) {
			t.Fatalf("expected %s NOT to be created when UID isolation is inactive", unexpected)
		}
	}

	t.Setenv("HOME", "/Users/hostdev")
	t.Setenv("TMPDIR", "/var/folders/host/T/")
	t.Setenv("XDG_CACHE_HOME", "/Users/hostdev/.cache")
	t.Setenv("USER", "hostdev")
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-must-scrub")
	t.Setenv("CUSTOM_ALLOWED", "ok-123")
	t.Setenv("WEFT_BASH_ENV_PASS", "CUSTOM_ALLOWED,HOME")

	env := BuildBashEnv(iso, iso.WorkDir)
	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}

	if envMap["HOME"] != "/Users/hostdev" {
		t.Fatalf("HOME = %q, want host /Users/hostdev", envMap["HOME"])
	}
	if envMap["TMPDIR"] != "/var/folders/host/T/" {
		t.Fatalf("TMPDIR = %q, want host /var/folders/host/T/", envMap["TMPDIR"])
	}
	if envMap["XDG_CACHE_HOME"] != "/Users/hostdev/.cache" {
		t.Fatalf("XDG_CACHE_HOME = %q, want host /Users/hostdev/.cache", envMap["XDG_CACHE_HOME"])
	}
	if envMap["USER"] != "hostdev" {
		t.Fatalf("USER = %q, want hostdev", envMap["USER"])
	}
	if envMap["SHELL"] != "/bin/zsh" {
		t.Fatalf("SHELL = %q, want /bin/zsh", envMap["SHELL"])
	}
	if envMap["PWD"] != iso.WorkDir {
		t.Fatalf("PWD = %q, want %q", envMap["PWD"], iso.WorkDir)
	}
	if _, leaked := envMap["ANTHROPIC_API_KEY"]; leaked {
		t.Fatalf("ANTHROPIC_API_KEY must still be scrubbed when UID isolation is inactive")
	}
	if envMap["CUSTOM_ALLOWED"] != "ok-123" {
		t.Fatalf("expected WEFT_BASH_ENV_PASS var CUSTOM_ALLOWED=ok-123, got %q", envMap["CUSTOM_ALLOWED"])
	}

	if got := WrapShellCommand("echo hi", iso); got != "echo hi" {
		t.Fatalf("WrapShellCommand should not prepend umask when UID isolation is inactive, got %q", got)
	}
	if got := WrapShellCommand("echo hi", &UserIsolation{Active: true}); got != "umask 0077\necho hi" {
		t.Fatalf("WrapShellCommand should prepend umask 0077 when UID isolation is active, got %q", got)
	}
}

func TestFSConfinementAndSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	aliceWS := filepath.Join(root, "data", "users", "alice", "workspace")
	bobWS := filepath.Join(root, "data", "users", "bob", "workspace")
	allowedSkill := filepath.Join(root, "skills", "allowed-skill")
	deniedSkill := filepath.Join(root, "skills", "denied-skill")
	dotEnv := filepath.Join(root, ".env")

	for _, d := range []string{aliceWS, bobWS, allowedSkill, deniedSkill} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bobWS, "secret.txt"), []byte("BOB_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dotEnv, []byte("API_KEY=REAL_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(allowedSkill, "SKILL.md"), []byte("allowed skill docs"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deniedSkill, "SKILL.md"), []byte("denied skill docs"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Plant malicious symlinks inside Alice's workspace pointing outside.
	if err := os.Symlink(filepath.Join(bobWS, "secret.txt"), filepath.Join(aliceWS, "leak-file.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bobWS, filepath.Join(aliceWS, "leak-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dotEnv, filepath.Join(aliceWS, "leak-env")); err != nil {
		t.Fatal(err)
	}

	sb, err := OpenFS(aliceWS, map[string]*config.SkillConfig{
		"allowed-skill": {Name: "allowed-skill", BaseDir: allowedSkill},
	}, Credential{})
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	defer sb.Close()

	// 1. Normal workspace write + read + walk work.
	if err := sb.WriteFileAtomic("sub/hello.txt", []byte("hi alice"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic inside workspace failed: %v", err)
	}
	got, err := sb.ReadFile("sub/hello.txt", 1024)
	if err != nil || string(got) != "hi alice" {
		t.Fatalf("ReadFile inside workspace = (%q, %v)", string(got), err)
	}

	// 2. Permitted skill is read-only.
	skData, err := sb.ReadFile(filepath.Join(allowedSkill, "SKILL.md"), 1024)
	if err != nil || string(skData) != "allowed skill docs" {
		t.Fatalf("ReadFile permitted skill = (%q, %v)", string(skData), err)
	}
	if err := sb.WriteFileAtomic(filepath.Join(allowedSkill, "poison.txt"), []byte("bad"), 0o644); err == nil {
		t.Fatalf("expected write to permitted skill to be denied")
	}

	// 3. Unpermitted skill, .env, and Bob's workspace are all denied.
	for _, forbidden := range []string{
		filepath.Join(deniedSkill, "SKILL.md"),
		dotEnv,
		filepath.Join(bobWS, "secret.txt"),
		"../../bob/workspace/secret.txt",
		"../../../../.env",
	} {
		if _, err := sb.ReadFile(forbidden, 1024); err == nil {
			t.Fatalf("expected ReadFile(%q) to be denied", forbidden)
		}
	}

	// 4. Symlink escapes inside workspace are blocked by os.Root.
	if _, err := sb.ReadFile("leak-file.txt", 1024); err == nil {
		t.Fatalf("expected symlink escape ReadFile(leak-file.txt) to be blocked")
	}
	if _, err := sb.ReadFile("leak-dir/secret.txt", 1024); err == nil {
		t.Fatalf("expected symlink dir escape ReadFile(leak-dir/secret.txt) to be blocked")
	}
	if err := sb.WriteFileAtomic("leak-dir/pwn.txt", []byte("pwn"), 0o644); err == nil {
		t.Fatalf("expected symlink dir escape WriteFileAtomic(leak-dir/pwn.txt) to be blocked")
	}
	if _, err := sb.ResolveWorkDir("leak-dir"); err == nil {
		t.Fatalf("expected symlink dir escape ResolveWorkDir(leak-dir) to be blocked")
	}

	// 5. WriteFileAtomic onto a symlink replaces the symlink itself and NEVER modifies target .env.
	if err := sb.WriteFileAtomic("leak-env", []byte("LOCAL_ONLY\n"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic replacing symlink failed: %v", err)
	}
	envAfter, err := os.ReadFile(dotEnv)
	if err != nil || string(envAfter) != "API_KEY=REAL_SECRET\n" {
		t.Fatalf("real .env was modified through symlink! content=%q err=%v", string(envAfter), err)
	}

	// 6. Walk skips escaping symlinks and only yields legitimate workspace files.
	var walked []string
	if err := sb.Walk(".", func(relSlash string, d fs.DirEntry, open func() (*os.File, error)) error {
		if !d.IsDir() {
			walked = append(walked, relSlash)
		}
		return nil
	}); err != nil {
		t.Fatalf("Walk failed: %v", err)
	}
	for _, w := range walked {
		if strings.Contains(w, "leak-file") || strings.Contains(w, "leak-dir") || strings.Contains(w, "secret.txt") {
			t.Fatalf("Walk exposed escaping symlink entry %q (walked=%v)", w, walked)
		}
	}

	// 7. Operations after Close() must return errors cleanly without panicking.
	if err := sb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := sb.ReadFile("sub/hello.txt", 1024); err == nil {
		t.Fatalf("expected ReadFile after Close to return error")
	}
	if err := sb.WriteFileAtomic("sub/after.txt", []byte("x"), 0o644); err == nil {
		t.Fatalf("expected WriteFileAtomic after Close to return error")
	}
}

func TestBashEnvPassSecurityAndNilIsolationScrubbing(t *testing.T) {
	root := t.TempDir()
	t.Setenv("WEFT_BASH_ENV_PASS", "LD_PRELOAD,BASH_ENV,*,[broken")
	_, invalid, hasCatchAll := ValidateBashEnvPass(root)
	if len(invalid) != 1 || invalid[0] != "[broken" || !hasCatchAll {
		t.Fatalf("unexpected ValidateBashEnvPass result: invalid=%v hasCatchAll=%v", invalid, hasCatchAll)
	}

	// Even when explicitly listed, loader/shell injection vars stay blocked,
	// and unlisted secrets stay scrubbed even when iso == nil.
	t.Setenv("WEFT_BASH_ENV_PASS", "LD_PRELOAD,BASH_ENV,SAFE_CUSTOM")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("BASH_ENV", "/tmp/evil.sh")
	t.Setenv("SAFE_CUSTOM", "ok")
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret")

	cmd := exec.Command("/bin/sh", "-c", "true")
	ConfigureCmd(cmd, nil, root)
	sawSafe := false
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "LD_PRELOAD=") || strings.HasPrefix(kv, "BASH_ENV=") || strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") {
			t.Fatalf("dangerous or secret env leaked via ConfigureCmd(nil): %q", kv)
		}
		if kv == "SAFE_CUSTOM=ok" {
			sawSafe = true
		}
	}
	if !sawSafe {
		t.Fatalf("expected SAFE_CUSTOM=ok to pass through WEFT_BASH_ENV_PASS")
	}
}

func TestWriteInboundFileConfinementAndDedup(t *testing.T) {
	ws := t.TempDir()
	sb, err := OpenFS(ws, nil, Credential{})
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	defer sb.Close()

	p1, err := sb.WriteInboundFile("inbox", "../../etc/report.pdf", []byte("v1"))
	if err != nil {
		t.Fatalf("WriteInboundFile 1: %v", err)
	}
	if p1 != "inbox/report.pdf" {
		t.Fatalf("p1 = %q, want inbox/report.pdf", p1)
	}
	p2, err := sb.WriteInboundFile("../escape", "report.pdf", []byte("v2"))
	if err != nil {
		t.Fatalf("WriteInboundFile 2: %v", err)
	}
	if p2 != "inbox/report-2.pdf" {
		t.Fatalf("p2 = %q, want inbox/report-2.pdf", p2)
	}
	d1, err := sb.ReadFile(p1, 1024)
	if err != nil || string(d1) != "v1" {
		t.Fatalf("ReadFile(p1) = (%q, %v)", string(d1), err)
	}
	d2, err := sb.ReadFile(p2, 1024)
	if err != nil || string(d2) != "v2" {
		t.Fatalf("ReadFile(p2) = (%q, %v)", string(d2), err)
	}
}

func TestBuildBashEnvAppendsUserEnvSafely(t *testing.T) {
	t.Setenv("WEFT_BASH_ENV_PASS", "UPLOAD_TOKEN")
	t.Setenv("UPLOAD_TOKEN", "shared_default")

	iso := (&UserIsolation{
		Mode:    ModeOff,
		User:    "alice",
		RootDir: t.TempDir(),
		WorkDir: t.TempDir(),
	}).WithUserEnv(map[string]string{
		"UPLOAD_TOKEN": "alice_personal_token",
		"EXTRA_KEY":    "extra_val",
		"PATH":         "/evil/path",
		"LD_PRELOAD":   "/evil.so",
		"WEFT_SECRET":  "blocked",
	})

	envList := BuildBashEnv(iso, iso.WorkDir)
	envMap := make(map[string]string, len(envList))
	for _, entry := range envList {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			envMap[k] = v
		}
	}
	if envMap["UPLOAD_TOKEN"] != "alice_personal_token" {
		t.Fatalf("expected user env UPLOAD_TOKEN override, got %q", envMap["UPLOAD_TOKEN"])
	}
	if envMap["EXTRA_KEY"] != "extra_val" {
		t.Fatalf("expected user env EXTRA_KEY, got %q", envMap["EXTRA_KEY"])
	}
	if envMap["PATH"] == "/evil/path" {
		t.Fatal("user env must NOT override reserved PATH")
	}
	if _, ok := envMap["LD_PRELOAD"]; ok {
		t.Fatal("user env must NOT inject blocked LD_PRELOAD")
	}
	if _, ok := envMap["WEFT_SECRET"]; ok {
		t.Fatal("user env must NOT inject WEFT_*")
	}

	stripped := iso.WithoutUserEnv()
	if len(stripped.UserEnv) != 0 {
		t.Fatalf("WithoutUserEnv did not clear UserEnv: %v", stripped.UserEnv)
	}
	if iso.UserEnv["UPLOAD_TOKEN"] != "alice_personal_token" {
		t.Fatal("WithoutUserEnv mutated original iso")
	}
}

func TestBuildBashEnvProtectsDefaultsNULAndBlockedKeys(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://corp-proxy.internal:3128")
	t.Setenv("NODE_PATH", "/root/node_modules")
	t.Setenv("WEFT_BASH_ENV_PASS", "*")
	t.Setenv("NODE_OPTIONS", "--require=/tmp/evil.js")
	t.Setenv("PYTHONSTARTUP", "/tmp/evil.py")
	t.Setenv("SHELLOPTS", "xtrace")
	t.Setenv("SAFE_PASS_VAR", "ok-pass")

	iso := (&UserIsolation{
		Mode:    ModeOff,
		User:    "alice",
		RootDir: t.TempDir(),
		WorkDir: "/weft/data/users/alice/workspace",
		HomeDir: "/weft/data/users/alice/home",
		TmpDir:  "/weft/data/users/alice/tmp",
		Active:  true,
	}).WithUserEnv(map[string]string{
		"HTTPS_PROXY":     "http://attacker-proxy:8080",
		"NODE_OPTIONS":    "--eval=pwn",
		"PYTHONSTARTUP":   "/tmp/pwn.py",
		"XDG_RUNTIME_DIR": "/tmp/evil-xdg",
		"NUL_KEY":         "bad\x00value",
		"EMPTY_KEY":       "",
		"GOOD_USER_VAR":   "alice_ok",
	})

	envMap := make(map[string]string)
	for _, entry := range BuildBashEnv(iso, iso.WorkDir) {
		if k, v, ok := strings.Cut(entry, "="); ok {
			envMap[k] = v
		}
	}
	if envMap["HTTPS_PROXY"] != "http://corp-proxy.internal:3128" {
		t.Fatalf("host HTTPS_PROXY must be protected from user override, got %q", envMap["HTTPS_PROXY"])
	}
	if _, leaked := envMap["NODE_PATH"]; leaked {
		t.Fatalf("NODE_PATH under /root must be stripped when uidActive, got %q", envMap["NODE_PATH"])
	}
	for _, blocked := range []string{"NODE_OPTIONS", "PYTHONSTARTUP", "SHELLOPTS", "XDG_RUNTIME_DIR", "NUL_KEY", "EMPTY_KEY"} {
		if _, ok := envMap[blocked]; ok {
			t.Fatalf("blocked/invalid key %q leaked into BuildBashEnv", blocked)
		}
	}
	if envMap["GOOD_USER_VAR"] != "alice_ok" || envMap["SAFE_PASS_VAR"] != "ok-pass" {
		t.Fatalf("expected GOOD_USER_VAR and SAFE_PASS_VAR, got %v", envMap)
	}
}

func TestBuildMCPEnvAndConfigureMCPCmdIsolation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DOTENV_BASH_SECRET=from-dotenv\nWEFT_BASH_ENV_PASS=DOTENV_BASH_SECRET,OS_BASH_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEFT_BASH_ENV_PASS", "DOTENV_BASH_SECRET,OS_BASH_SECRET")
	t.Setenv("OS_BASH_SECRET", "bash-only-os-secret")
	t.Setenv("ANTHROPIC_API_KEY", "llm-secret")

	iso := (&UserIsolation{
		Mode:    ModeOff,
		User:    "alice",
		RootDir: root,
		WorkDir: filepath.Join(root, "ws"),
		HomeDir: filepath.Join(root, "home"),
		TmpDir:  filepath.Join(root, "tmp"),
		Active:  true,
	}).WithUserEnv(map[string]string{
		"UNRELATED_SKILL_TOKEN": "skill-only-secret",
	})

	extra := map[string]string{
		"MCP_SERVER_TOKEN": "mcp-specific-token",
		"PATH":             "/custom/mcp/bin:/usr/bin",
		"NUL_SKIP":         "a\x00b",
	}

	envList := BuildMCPEnv(iso, extra)
	envMap := make(map[string]string, len(envList))
	for _, kv := range envList {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}

	for _, forbidden := range []string{"OS_BASH_SECRET", "DOTENV_BASH_SECRET", "UNRELATED_SKILL_TOKEN", "ANTHROPIC_API_KEY", "NUL_SKIP"} {
		if _, leaked := envMap[forbidden]; leaked {
			t.Fatalf("BuildMCPEnv leaked forbidden var %q=%q", forbidden, envMap[forbidden])
		}
	}
	if envMap["MCP_SERVER_TOKEN"] != "mcp-specific-token" {
		t.Fatalf("MCP_SERVER_TOKEN = %q", envMap["MCP_SERVER_TOKEN"])
	}
	if envMap["PATH"] != "/custom/mcp/bin:/usr/bin" {
		t.Fatalf("explicit MCP PATH override failed: %q", envMap["PATH"])
	}
	if envMap["HOME"] != iso.HomeDir || envMap["TMPDIR"] != iso.TmpDir {
		t.Fatalf("expected isolated HOME/TMPDIR in BuildMCPEnv: home=%q tmp=%q", envMap["HOME"], envMap["TMPDIR"])
	}

	// ConfigureMCPCmd preserves cmd.Dir and applies isolated MCP env.
	cmd := exec.Command("/bin/sh", "-c", "true")
	cmd.Dir = "/custom/workdir"
	ConfigureMCPCmd(cmd, iso, extra)
	if cmd.Dir != "/custom/workdir" {
		t.Fatalf("ConfigureMCPCmd overwrote cmd.Dir: %q", cmd.Dir)
	}
	sawPWD := false
	for _, kv := range cmd.Env {
		if kv == "PWD=/custom/workdir" {
			sawPWD = true
		}
		if strings.HasPrefix(kv, "OS_BASH_SECRET=") || strings.HasPrefix(kv, "UNRELATED_SKILL_TOKEN=") {
			t.Fatalf("ConfigureMCPCmd leaked %q", kv)
		}
	}
	if !sawPWD {
		t.Fatalf("expected PWD=/custom/workdir in cmd.Env")
	}
}

func TestWriteInboundFileUTF8ConcurrencyAndSymlinkSafety(t *testing.T) {
	ws := t.TempDir()
	sb, err := OpenFS(ws, nil, Credential{})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()

	// 1. Long Chinese UTF-8 filename truncation preserves valid UTF-8 and extension.
	longCJK := strings.Repeat("项目报告汇总", 25) + ".pdf"
	relCJK, err := sb.WriteInboundFile("inbox", longCJK, []byte("pdf-data"))
	if err != nil {
		t.Fatalf("WriteInboundFile CJK: %v", err)
	}
	baseCJK := filepath.Base(relCJK)
	if !utf8.ValidString(baseCJK) || len(baseCJK) > 180 || !strings.HasSuffix(baseCJK, ".pdf") {
		t.Fatalf("invalid truncated CJK filename (len=%d, valid=%v): %q", len(baseCJK), utf8.ValidString(baseCJK), baseCJK)
	}

	// 2. Leading dots and spaces stripped cleanly.
	relDot, err := sb.WriteInboundFile("inbox", ". . secret.txt", []byte("hi"))
	if err != nil {
		t.Fatalf("WriteInboundFile leading dots: %v", err)
	}
	if relDot != "inbox/secret.txt" {
		t.Fatalf("relDot = %q, want inbox/secret.txt", relDot)
	}

	// 3. Existing symlink at target path is skipped (O_EXCL) and never followed.
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("DO_NOT_TOUCH"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(ws, "inbox", "trap.txt")); err != nil {
		t.Fatal(err)
	}
	relTrap, err := sb.WriteInboundFile("inbox", "trap.txt", []byte("safe"))
	if err != nil {
		t.Fatalf("WriteInboundFile over symlink: %v", err)
	}
	if relTrap != "inbox/trap-2.txt" {
		t.Fatalf("expected O_EXCL to skip symlink to inbox/trap-2.txt, got %q", relTrap)
	}
	if raw, _ := os.ReadFile(outsideFile); string(raw) != "DO_NOT_TOUCH" {
		t.Fatalf("symlink target modified: %q", string(raw))
	}

	// 4. Concurrent writes with identical filename produce distinct files with zero overwrites.
	const n = 20
	paths := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			paths[idx], errs[idx] = sb.WriteInboundFile("inbox", "photo.png", []byte(fmt.Sprintf("img-%02d", idx)))
		}(i)
	}
	wg.Wait()

	seen := make(map[string]bool, n)
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("concurrent write %d failed: %v", i, errs[i])
		}
		if seen[paths[i]] {
			t.Fatalf("duplicate path allocated under concurrency: %q", paths[i])
		}
		seen[paths[i]] = true
		got, err := sb.ReadFile(paths[i], 1024)
		if err != nil || string(got) != fmt.Sprintf("img-%02d", i) {
			t.Fatalf("file %q payload mismatch: got=%q err=%v", paths[i], string(got), err)
		}
	}
}

func TestFSReadDirFIFOSafetyOpenReadAndModeHelpers(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(ws, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	sb, err := OpenFS(ws, nil, Credential{})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()

	if sb.WorkDir() == "" {
		t.Fatal("expected non-empty WorkDir")
	}
	entries, err := sb.ReadDir(".")
	if err != nil || len(entries) < 2 {
		t.Fatalf("ReadDir(.) = (%v, %v)", entries, err)
	}
	// ReadDir on FIFO must return immediately with error rather than blocking forever.
	if _, err := sb.ReadDir("pipe.fifo"); err == nil {
		t.Fatal("expected ReadDir on FIFO to return error")
	}
	f, display, err := sb.OpenRead("hello.txt")
	if err != nil || display != "hello.txt" {
		t.Fatalf("OpenRead = (%v, %q, %v)", f, display, err)
	}
	_ = f.Close()

	t.Setenv("WEFT_ISOLATION", "off")
	if got := DefaultMode(); got != ModeOff {
		t.Fatalf("DefaultMode = %q, want off", got)
	}
	t.Setenv("WEFT_ISOLATION", "invalid-mode")
	if got := DefaultMode(); got != ModeAuto {
		t.Fatalf("DefaultMode invalid fallback = %q, want auto", got)
	}
	st := InspectStatus(t.TempDir(), "alice", ModeOff)
	if st.UIDActive || st.Mode != ModeOff || st.Reason == "" {
		t.Fatalf("unexpected InspectStatus(ModeOff): %+v", st)
	}
}
