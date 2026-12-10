package session

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestUserEnvPersistenceAndParsing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "alice")

	// Missing dir returns empty non-nil map WITHOUT creating dir or lock file.
	got, err := LoadUserEnv(dir)
	if err != nil || len(got) != 0 {
		t.Fatalf("initial LoadUserEnv = (%v, %v), want empty map", got, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("LoadUserEnv must not create missing userDir, stat err=%v", err)
	}
	existedMissing, err := UnsetUserEnv(dir, "UPLOAD_TOKEN")
	if err != nil || existedMissing {
		t.Fatalf("UnsetUserEnv on missing dir = (%v, %v), want (false, nil)", existedMissing, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("UnsetUserEnv on missing dir must not create userDir, stat err=%v", err)
	}

	// Reject reserved / blocked / invalid keys and bad values.
	for _, bad := range []string{"PATH", "HOME", "WEFT_FOO", "LD_PRELOAD", "NODE_OPTIONS", "SHELLOPTS", "123BAD", "BAD-KEY"} {
		if err := SetUserEnv(dir, bad, "val"); err == nil {
			t.Fatalf("expected error setting forbidden key %q", bad)
		}
	}
	if err := SetUserEnv(dir, "UPLOAD_TOKEN", ""); err == nil {
		t.Fatal("expected error setting empty value")
	}
	if err := SetUserEnv(dir, "UPLOAD_TOKEN", "bad\x00value"); err == nil {
		t.Fatal("expected error setting NUL byte value")
	}
	if err := SetUserEnv(dir, "UPLOAD_TOKEN", strings.Repeat("x", maxUserEnvValueBytes+1)); err == nil {
		t.Fatal("expected error setting oversized value")
	}

	// Persist and verify directory (0700) + file (0600) permissions + reload.
	if err := SetUserEnv(dir, "UPLOAD_TOKEN", "sk-secret-value-1234"); err != nil {
		t.Fatalf("SetUserEnv: %v", err)
	}
	if err := SetUserEnv(dir, "MY_MCP_TOKEN", "tok_abc"); err != nil {
		t.Fatalf("SetUserEnv 2: %v", err)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat userDir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("userDir mode = %04o, want 0700", dirInfo.Mode().Perm())
	}
	info, err := os.Stat(UserEnvPath(dir))
	if err != nil {
		t.Fatalf("stat env.json: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("env.json mode = %04o, want 0600", info.Mode().Perm())
	}

	loaded, err := LoadUserEnv(dir)
	if err != nil {
		t.Fatalf("LoadUserEnv: %v", err)
	}
	if loaded["UPLOAD_TOKEN"] != "sk-secret-value-1234" || loaded["MY_MCP_TOKEN"] != "tok_abc" {
		t.Fatalf("unexpected loaded user env: %v", loaded)
	}

	// Unset existing & nonexistent key.
	existed, err := UnsetUserEnv(dir, "UPLOAD_TOKEN")
	if err != nil || !existed {
		t.Fatalf("UnsetUserEnv existing = (%v, %v), want (true, nil)", existed, err)
	}
	existed2, err := UnsetUserEnv(dir, "UPLOAD_TOKEN")
	if err != nil || existed2 {
		t.Fatalf("UnsetUserEnv missing = (%v, %v), want (false, nil)", existed2, err)
	}
	loaded2, _ := LoadUserEnv(dir)
	if _, ok := loaded2["UPLOAD_TOKEN"]; ok || loaded2["MY_MCP_TOKEN"] != "tok_abc" {
		t.Fatalf("unexpected user env after unset: %v", loaded2)
	}

	// ParseSetArgs variants (space, tab, newline, equals).
	k, v, err := ParseSetArgs("UPLOAD_TOKEN sk-12345")
	if err != nil || k != "UPLOAD_TOKEN" || v != "sk-12345" {
		t.Fatalf("ParseSetArgs space form = (%q, %q, %v)", k, v, err)
	}
	k, v, err = ParseSetArgs("UPLOAD_TOKEN\tsk-tab-123")
	if err != nil || k != "UPLOAD_TOKEN" || v != "sk-tab-123" {
		t.Fatalf("ParseSetArgs tab form = (%q, %q, %v)", k, v, err)
	}
	k, v, err = ParseSetArgs("UPLOAD_TOKEN\nsk-newline-123")
	if err != nil || k != "UPLOAD_TOKEN" || v != "sk-newline-123" {
		t.Fatalf("ParseSetArgs newline form = (%q, %q, %v)", k, v, err)
	}
	k, v, err = ParseSetArgs("UPLOAD_TOKEN=Bearer my token with spaces")
	if err != nil || k != "UPLOAD_TOKEN" || v != "Bearer my token with spaces" {
		t.Fatalf("ParseSetArgs equals form = (%q, %q, %v)", k, v, err)
	}
	k, v, err = ParseSetArgs("UPLOAD_TOKEN value=with=equals")
	if err != nil || k != "UPLOAD_TOKEN" || v != "value=with=equals" {
		t.Fatalf("ParseSetArgs value with equals = (%q, %q, %v)", k, v, err)
	}

	// ParseSetArgs must NEVER reflect mistyped secrets in errors or hardcode /set.
	for _, leaky := range []string{
		"UPLOAD_TOKEN",
		"UPLOAD_TOKEN:super_secret_999",
		"=super_secret_999",
		"UPLOAD_TOKEN:super_secret_999=abc",
		"sk-secret123=val",
		"sk-super_secret_999 extra",
	} {
		_, _, err := ParseSetArgs(leaky)
		if err == nil {
			t.Fatalf("expected error for %q", leaky)
		}
		if strings.Contains(err.Error(), "super_secret_999") || strings.Contains(err.Error(), "sk-secret123") {
			t.Fatalf("ParseSetArgs(%q) leaked secret in error: %v", leaky, err)
		}
		if strings.Contains(err.Error(), "/set") {
			t.Fatalf("ParseSetArgs(%q) should use neutral wording without /set: %v", leaky, err)
		}
	}
	if _, _, err := ParseSetArgs("LD_PRELOAD=/tmp/evil.so"); err == nil || !strings.Contains(err.Error(), "reserved or blocked") {
		t.Fatalf("expected reserved/blocked error for LD_PRELOAD, got %v", err)
	}
	if _, _, err := ParseSetArgs("UPLOAD_TOKEN bad\x00val"); err == nil {
		t.Fatal("expected error for NUL byte in ParseSetArgs")
	}

	// Unified MaskEnvValue rule: <=8 -> ****, 9..15 -> 2…2, >=16 -> 4…4 (rune-safe).
	maskCases := []struct {
		in   string
		want string
	}{
		{"", "****"},
		{"short", "****"},
		{"12345678", "****"},
		{"123456789", "12…89"},
		{"sk-1234567890", "sk…90"},
		{"123456789012345", "12…45"},
		{"1234567890123456", "1234…3456"},
		{"sk-secret-alice-7777", "sk-s…7777"},
		{"一二三四五六七八九十", "一二…九十"},
		{"一二三四五六七八九十甲乙丙丁戊己", "一二三四…丙丁戊己"},
	}
	for _, tc := range maskCases {
		if got := MaskEnvValue(tc.in); got != tc.want {
			t.Fatalf("MaskEnvValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestUserEnvSecurityConfinementAndLimits(t *testing.T) {
	base := t.TempDir()
	aliceDir := filepath.Join(base, "alice")
	bobDir := filepath.Join(base, "bob")
	if err := os.MkdirAll(aliceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SetUserEnv(bobDir, "BOB_SECRET", "bob_only_value"); err != nil {
		t.Fatal(err)
	}

	// 1. Escaping symlink as env.json must be rejected.
	if err := os.Symlink(UserEnvPath(bobDir), UserEnvPath(aliceDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUserEnv(aliceDir); err == nil {
		t.Fatal("expected LoadUserEnv to reject symlinked env.json")
	}
	_ = os.Remove(UserEnvPath(aliceDir))

	// 2. In-directory symlink as env.json must also be rejected (O_NOFOLLOW).
	otherFile := filepath.Join(aliceDir, "other.json")
	if err := os.WriteFile(otherFile, []byte(`{"vars":{"K":"v"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other.json", UserEnvPath(aliceDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUserEnv(aliceDir); err == nil {
		t.Fatal("expected LoadUserEnv to reject in-dir symlinked env.json")
	}
	_ = os.Remove(UserEnvPath(aliceDir))

	// 3. FIFO named pipe as env.json must fail cleanly without hanging.
	if err := syscall.Mkfifo(UserEnvPath(aliceDir), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if _, err := LoadUserEnv(aliceDir); err == nil {
		t.Fatal("expected LoadUserEnv to reject FIFO env.json")
	}
	_ = os.Remove(UserEnvPath(aliceDir))

	// 4. Hand-edited env.json filters invalid/empty/NUL values consistently.
	handEdited := `{"vars":{"GOOD":"ok","EMPTY":"","HAS_NUL":"a\u0000b","PATH":"/evil","NODE_OPTIONS":"--eval"}}`
	if err := os.WriteFile(UserEnvPath(aliceDir), []byte(handEdited), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadUserEnv(aliceDir)
	if err != nil {
		t.Fatalf("LoadUserEnv hand-edited: %v", err)
	}
	if len(loaded) != 1 || loaded["GOOD"] != "ok" {
		t.Fatalf("expected only GOOD=ok after filtering, got %v", loaded)
	}

	// 5. Oversized env.json (>1 MiB) is rejected.
	big := `{"vars":{"BIG":"` + strings.Repeat("a", maxUserEnvFileBytes+10) + `"}}`
	if err := os.WriteFile(UserEnvPath(aliceDir), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUserEnv(aliceDir); err == nil {
		t.Fatal("expected error for oversized env.json")
	}
	_ = os.Remove(UserEnvPath(aliceDir))

	// 6. Enforce maxUserEnvKeys cap (256), while updating existing key still works.
	capDir := filepath.Join(base, "cap")
	for i := range maxUserEnvKeys {
		if err := SetUserEnv(capDir, fmt.Sprintf("K_%03d", i), "v"); err != nil {
			t.Fatalf("SetUserEnv %d failed: %v", i, err)
		}
	}
	if err := SetUserEnv(capDir, "K_OVERFLOW", "v"); err == nil {
		t.Fatal("expected error exceeding maxUserEnvKeys")
	}
	if err := SetUserEnv(capDir, "K_000", "updated"); err != nil {
		t.Fatalf("updating existing key at cap should succeed: %v", err)
	}
}

func TestUserEnvConcurrencyAndLockCleanup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "concurrent")
	const workers = 20

	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			// Mix cleaned and dotted paths to verify canonical locking.
			target := dir
			if idx%2 == 1 {
				target = filepath.Join(dir, ".", "")
			}
			errs[idx] = SetUserEnv(target, fmt.Sprintf("VAR_%02d", idx), fmt.Sprintf("val_%02d", idx))
			_, _ = LoadUserEnv(target)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
	loaded, err := LoadUserEnv(dir)
	if err != nil {
		t.Fatalf("LoadUserEnv: %v", err)
	}
	if len(loaded) != workers {
		t.Fatalf("expected all %d concurrent writes preserved, got %d (%v)", workers, len(loaded), loaded)
	}

	// Ref-counted mutex map must have no leaked entry for dir once unlocked.
	userEnvLockMu.Lock()
	_, leaked := userEnvLocks[canonicalDirKey(dir)]
	userEnvLockMu.Unlock()
	if leaked {
		t.Fatal("userEnvLocks leaked mutex entry after all callers unlocked")
	}
}

func TestHelperCrossProcessSetUserEnv(t *testing.T) {
	if os.Getenv("GO_WANT_USERENV_FLOCK_HELPER") != "1" {
		return
	}
	dir := os.Getenv("USERENV_TEST_DIR")
	prefix := os.Getenv("USERENV_TEST_PREFIX")
	for i := range 15 {
		if err := SetUserEnv(dir, fmt.Sprintf("%s_%02d", prefix, i), fmt.Sprintf("v_%02d", i)); err != nil {
			fmt.Fprintf(os.Stderr, "helper SetUserEnv failed: %v\n", err)
			os.Exit(2)
		}
	}
	os.Exit(0)
}

func TestUserEnvCrossProcessFlock(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "xproc")

	cmd := exec.Command(exe, "-test.run=^TestHelperCrossProcessSetUserEnv$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_USERENV_FLOCK_HELPER=1",
		"USERENV_TEST_DIR="+dir,
		"USERENV_TEST_PREFIX=CHILD",
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}

	for i := range 15 {
		if err := SetUserEnv(dir, fmt.Sprintf("PARENT_%02d", i), fmt.Sprintf("p_%02d", i)); err != nil {
			t.Fatalf("parent SetUserEnv %d: %v", i, err)
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper failed: %v", err)
	}

	loaded, err := LoadUserEnv(dir)
	if err != nil {
		t.Fatalf("LoadUserEnv: %v", err)
	}
	if len(loaded) != 30 {
		t.Fatalf("cross-process flock lost updates: got %d keys, want 30", len(loaded))
	}
}
