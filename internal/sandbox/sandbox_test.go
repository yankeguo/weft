package sandbox

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
