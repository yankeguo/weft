package session

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUserEnvPersistenceAndParsing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "alice")

	// Missing file returns empty non-nil map.
	got, err := LoadUserEnv(dir)
	if err != nil || len(got) != 0 {
		t.Fatalf("initial LoadUserEnv = (%v, %v), want empty map", got, err)
	}

	// Reject reserved / blocked / invalid keys.
	for _, bad := range []string{"PATH", "HOME", "WEFT_FOO", "LD_PRELOAD", "123BAD", "BAD-KEY"} {
		if err := SetUserEnv(dir, bad, "val"); err == nil {
			t.Fatalf("expected error setting forbidden key %q", bad)
		}
	}
	if err := SetUserEnv(dir, "UPLOAD_TOKEN", ""); err == nil {
		t.Fatal("expected error setting empty value")
	}

	// Persist and verify permissions + reload.
	if err := SetUserEnv(dir, "UPLOAD_TOKEN", "sk-secret-value-1234"); err != nil {
		t.Fatalf("SetUserEnv: %v", err)
	}
	if err := SetUserEnv(dir, "MY_MCP_TOKEN", "tok_abc"); err != nil {
		t.Fatalf("SetUserEnv 2: %v", err)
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

	// ParseSetArgs variants.
	k, v, err := ParseSetArgs("UPLOAD_TOKEN sk-12345")
	if err != nil || k != "UPLOAD_TOKEN" || v != "sk-12345" {
		t.Fatalf("ParseSetArgs space form = (%q, %q, %v)", k, v, err)
	}
	k, v, err = ParseSetArgs("UPLOAD_TOKEN=Bearer my token with spaces")
	if err != nil || k != "UPLOAD_TOKEN" || v != "Bearer my token with spaces" {
		t.Fatalf("ParseSetArgs equals form = (%q, %q, %v)", k, v, err)
	}
	k, v, err = ParseSetArgs("UPLOAD_TOKEN value=with=equals")
	if err != nil || k != "UPLOAD_TOKEN" || v != "value=with=equals" {
		t.Fatalf("ParseSetArgs value with equals = (%q, %q, %v)", k, v, err)
	}
	if _, _, err := ParseSetArgs("UPLOAD_TOKEN"); err == nil {
		t.Fatal("expected error for missing value")
	}

	if MaskEnvValue("short") != "****" {
		t.Fatalf("MaskEnvValue short = %q", MaskEnvValue("short"))
	}
	if MaskEnvValue("sk-1234567890") != "sk-1…7890" {
		t.Fatalf("MaskEnvValue long = %q", MaskEnvValue("sk-1234567890"))
	}
}
