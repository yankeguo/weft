package session

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yankeguo/weft/internal/llm"
)

func TestValidateUserAndWorkDir(t *testing.T) {
	badUsers := []string{"", ".", "..", "../etc", "a/b", `a\b`, "bad user", ".hidden", "feishu:ou_1"}
	for _, u := range badUsers {
		if err := ValidateUser(u); err == nil {
			t.Errorf("expected ValidateUser(%q) to fail", u)
		}
	}
	goodUsers := []string{"cli", "feishu_ou_8f3a", "tg-123456", "alice.dev"}
	for _, u := range goodUsers {
		if err := ValidateUser(u); err != nil {
			t.Errorf("expected ValidateUser(%q) to pass, got %v", u, err)
		}
	}

	rootDir := t.TempDir()

	// cli gets data/users/cli/workspace/ automatically created
	cliCtx, err := ResolveUserContext(rootDir, "")
	if err != nil {
		t.Fatalf("ResolveUserContext cli failed: %v", err)
	}
	wantCLIWS := filepath.Join(rootDir, "data", "users", "cli", "workspace")
	if cliCtx.User != DefaultUser || cliCtx.WorkDir != wantCLIWS || cliCtx.WorkspaceDir != wantCLIWS {
		t.Fatalf("unexpected cliCtx: %+v", cliCtx)
	}
	if info, err := os.Stat(wantCLIWS); err != nil || !info.IsDir() {
		t.Fatalf("expected cli workspace dir to be created: %v", err)
	}

	// non-cli user gets identical per-user layout data/users/<user>/workspace/
	botCtx, err := ResolveUserContext(rootDir, "feishu_ou_1")
	if err != nil {
		t.Fatalf("ResolveUserContext bot failed: %v", err)
	}
	wantWS := filepath.Join(rootDir, "data", "users", "feishu_ou_1", "workspace")
	if botCtx.WorkDir != wantWS {
		t.Fatalf("bot WorkDir = %q, want %q", botCtx.WorkDir, wantWS)
	}
	if info, err := os.Stat(wantWS); err != nil || !info.IsDir() {
		t.Fatalf("expected user workspace dir to be created: %v", err)
	}
}

func TestStoreLifecycleAssetsAndLazyHydration(t *testing.T) {
	rootDir := t.TempDir()
	store := NewStore(rootDir)

	uctx, err := ResolveUserContext(rootDir, "cli")
	if err != nil {
		t.Fatalf("ResolveUserContext failed: %v", err)
	}

	sess, err := store.Create(uctx, Meta{
		Agent: "default",
		Model: "claude-sonnet",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	imgBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x01, 0x02}
	msg1 := llm.Message{
		Role: llm.RoleUser,
		Parts: []llm.ContentPart{
			llm.TextPart("Inspect this image"),
			llm.ImagePart("image/png", imgBytes, "shot.png"),
		},
	}
	if err := store.AppendMessage(sess, msg1); err != nil {
		t.Fatalf("AppendMessage failed: %v", err)
	}

	// Send the same image again inside a tool result to verify per-session deduplication
	msg2 := llm.Message{
		Role: llm.RoleTool,
		Parts: []llm.ContentPart{
			llm.ToolResultPart("call_1", "read_file", []llm.ContentPart{
				llm.TextPart("ok"),
				llm.ImagePart("image/png", imgBytes, "dup.png"),
			}, false),
		},
	}
	if err := store.AppendMessage(sess, msg2); err != nil {
		t.Fatalf("AppendMessage tool failed: %v", err)
	}

	if err := store.AppendAgentSwitch(sess, "reviewer", "gpt-5"); err != nil {
		t.Fatalf("AppendAgentSwitch failed: %v", err)
	}
	if err := store.AppendUsage(sess, llm.Usage{InputTokens: 100, OutputTokens: 50}); err != nil {
		t.Fatalf("AppendUsage failed: %v", err)
	}

	// Verify JSONL does NOT contain raw base64 and has exactly 1 deduplicated asset file
	rawLog, err := os.ReadFile(sess.LogPath())
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if strings.Contains(string(rawLog), "iVBORw") {
		t.Fatalf("session.jsonl must not store inline base64 data")
	}
	if sess.AssetCount() != 1 {
		t.Fatalf("expected 1 deduplicated asset, got %d", sess.AssetCount())
	}

	// Reload from disk: images must be lazy-loaded (Data == nil)
	loaded, err := store.Load("cli", sess.Meta.ID)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.Meta.Agent != "reviewer" || loaded.Meta.Model != "gpt-5" || loaded.Meta.Title != "Inspect this image" {
		t.Fatalf("unexpected loaded meta: %+v", loaded.Meta)
	}
	if loaded.Usage.InputTokens != 100 || loaded.Usage.OutputTokens != 50 {
		t.Fatalf("unexpected usage: %+v", loaded.Usage)
	}
	if len(loaded.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(loaded.Messages))
	}
	imgPart := loaded.Messages[0].Parts[1]
	if len(imgPart.Data) != 0 || !strings.HasPrefix(imgPart.AssetPath, "assets/") {
		t.Fatalf("expected lazy image part without in-memory Data, got %+v", imgPart)
	}

	// Path traversal check on ReadAsset
	if _, err := loaded.ReadAsset("../session.jsonl"); err == nil {
		t.Fatalf("expected ReadAsset traversal error")
	}

	// Hydrate lazily before sending to a vision model
	hydrated, err := loaded.HydrateMessages(loaded.Messages)
	if err != nil {
		t.Fatalf("HydrateMessages failed: %v", err)
	}
	if !bytes.Equal(hydrated[0].Parts[1].Data, imgBytes) {
		t.Fatalf("hydrated user image bytes mismatch")
	}
	if !bytes.Equal(hydrated[1].Parts[0].ToolResult[1].Data, imgBytes) {
		t.Fatalf("hydrated tool image bytes mismatch")
	}

	// List uses lightweight summary scanner and must match loaded metadata/counts/usage.
	sums, err := store.List("cli")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(sums) != 1 || sums[0].MessageCount != 2 || sums[0].AssetCount != 1 || sums[0].Usage.InputTokens != 100 || sums[0].Meta.Agent != "reviewer" {
		t.Fatalf("unexpected session summary: %+v", sums)
	}

	// Delete removes entire session directory atomically
	if err := store.Delete("cli", sess.Meta.ID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := os.Stat(sess.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected session directory to be completely removed")
	}
}

func TestSanitizeUserKey(t *testing.T) {
	// Clean single-segment and unambiguous multi-segment keys stay unchanged.
	if k := SanitizeUserKey("cli"); k != "cli" {
		t.Fatalf("single-segment cli = %q", k)
	}
	if k := SanitizeUserKey("feishu", "ou_12345"); k != "feishu_ou_12345" || ValidateUser(k) != nil {
		t.Fatalf("unexpected clean key: %q", k)
	}
	if k := SanitizeUserKey("feishu", "chat", "oc_123"); k != "feishu_chat_oc_123" || ValidateUser(k) != nil {
		t.Fatalf("unexpected clean group key: %q", k)
	}

	// Ambiguous multi-segment boundaries MUST hash and NEVER collide.
	g1 := SanitizeUserKey("feishu", "chat", "oc_123")
	g2 := SanitizeUserKey("feishu", "chat_oc_123")
	g3 := SanitizeUserKey("feishu_chat", "oc_123")
	if g1 == g2 || g1 == g3 || g2 == g3 {
		t.Fatalf("cross-boundary user key collision: g1=%q g2=%q g3=%q", g1, g2, g3)
	}
	a1 := SanitizeUserKey("a", "b_c")
	a2 := SanitizeUserKey("a_b", "c")
	if a1 == a2 {
		t.Fatalf("underscore-in-prefix collision: a1=%q a2=%q", a1, a2)
	}
	// Multi-segment ending with _[12hex] must hash so it cannot collide with a hashed key.
	hexLike := SanitizeUserKey("feishu", "ou_123_0123456789ab")
	if hexLike == "feishu_ou_123_0123456789ab" || ValidateUser(hexLike) != nil {
		t.Fatalf("expected hex-like suffix to be hashed, got %q", hexLike)
	}

	k2 := SanitizeUserKey("corp/feishu", "chat", "oc:abc/def")
	k3 := SanitizeUserKey("corp/feishu", "chat", "oc_abc_def")
	if ValidateUser(k2) != nil || ValidateUser(k3) != nil {
		t.Fatalf("expected sanitized keys to pass ValidateUser: %q %q", k2, k3)
	}
	if k2 == k3 {
		t.Fatalf("sanitized keys should not collide: %q == %q", k2, k3)
	}
	long := SanitizeUserKey("feishu", string(bytes.Repeat([]byte("a"), 200)))
	if len(long) > 128 || ValidateUser(long) != nil {
		t.Fatalf("long sanitized key invalid (len=%d): %q", len(long), long)
	}
	if def := SanitizeUserKey("", "   "); def != DefaultUser {
		t.Fatalf("empty parts = %q, want %q", def, DefaultUser)
	}
}

func TestLookupUserContextAndUserMeta(t *testing.T) {
	root := t.TempDir()

	// LookupUserContext must NOT create directories on disk for nonexistent users.
	if _, ok, err := LookupUserContext(root, "ghost"); err != nil || ok {
		t.Fatalf("LookupUserContext ghost = (_, %v, %v), want (false, nil)", ok, err)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "users", "ghost")); !os.IsNotExist(err) {
		t.Fatalf("LookupUserContext must not create user dir, stat err=%v", err)
	}
	if _, _, err := LookupUserContext(root, "../escape"); err == nil {
		t.Fatal("expected error for invalid user in LookupUserContext")
	}

	// After ResolveUserContext + SaveUserMeta, LookupUserContext finds workspace & meta.
	uctx, err := ResolveUserContext(root, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveUserMeta(uctx.UserDir, UserMeta{User: "alice", DisplayName: "Alice", Channel: "feishu"}); err != nil {
		t.Fatalf("SaveUserMeta: %v", err)
	}
	metaInfo, err := os.Stat(filepath.Join(uctx.UserDir, "user.yaml"))
	if err != nil || metaInfo.Mode().Perm() != 0o600 {
		t.Fatalf("user.yaml mode = %v (err=%v), want 0600", metaInfo, err)
	}

	looked, ok, err := LookupUserContext(root, "alice")
	if err != nil || !ok || looked.Meta.DisplayName != "Alice" || looked.WorkDir != uctx.WorkDir {
		t.Fatalf("LookupUserContext alice = (%+v, %v, %v)", looked, ok, err)
	}

	// Symlinked user.yaml must be rejected.
	_ = os.Remove(filepath.Join(uctx.UserDir, "user.yaml"))
	if err := os.Symlink("/etc/hosts", filepath.Join(uctx.UserDir, "user.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUserMeta(uctx.UserDir); err == nil {
		t.Fatal("expected LoadUserMeta to reject symlinked user.yaml")
	}
}

func TestStoreTruncatedTrailingLineAndLockCleanup(t *testing.T) {
	root := t.TempDir()
	store := NewStore(root)

	uctx, err := ResolveUserContext(root, "alice")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create(uctx, Meta{Agent: "default", Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage(sess, llm.Message{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("hello")}}); err != nil {
		t.Fatal(err)
	}

	// Simulate crash mid-append: partial JSON line without trailing '\n'.
	f, err := os.OpenFile(sess.LogPath(), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"message","message":{"role":"assistant"`)
	_ = f.Close()

	loaded, err := store.Load("alice", sess.Meta.ID)
	if err != nil {
		t.Fatalf("Load should tolerate truncated trailing line: %v", err)
	}
	if len(loaded.Messages) != 1 || loaded.Messages[0].TextContent() != "hello" {
		t.Fatalf("unexpected loaded messages: %+v", loaded.Messages)
	}
	latest, err := store.Latest("alice")
	if err != nil || latest.Meta.ID != sess.Meta.ID {
		t.Fatalf("Latest failed: (%+v, %v)", latest, err)
	}
	users, err := store.ListUsers()
	if err != nil || len(users) != 1 || users[0] != "alice" {
		t.Fatalf("ListUsers = (%v, %v), want [alice]", users, err)
	}

	// Mid-file corruption (terminated with '\n') MUST still fail Load.
	f2, err := os.OpenFile(sess.LogPath(), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f2.WriteString("\n" + `{"type":"usage","usage":{"input_tokens":1}}` + "\n")
	_ = f2.Close()
	if _, err := store.Load("alice", sess.Meta.ID); err == nil {
		t.Fatal("expected error for mid-file corrupt JSONL line")
	}

	// Ref-counted Store.Lock drains locks map cleanly.
	unlock := store.Lock("alice", sess.Meta.ID)
	unlock()
	store.mu.Lock()
	remaining := len(store.locks)
	store.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("Store.locks leaked %d entries after unlock", remaining)
	}
}
