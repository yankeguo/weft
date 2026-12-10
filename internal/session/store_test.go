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

func TestSanitizeUserKeyAndThreadBinding(t *testing.T) {
	k1 := SanitizeUserKey("feishu", "ou_12345")
	if k1 != "feishu_ou_12345" || ValidateUser(k1) != nil {
		t.Fatalf("unexpected clean key: %q", k1)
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

	root := t.TempDir()
	uctx, err := ResolveUserContext(root, k1)
	if err != nil {
		t.Fatalf("ResolveUserContext: %v", err)
	}
	store := NewStore(root)

	s1, created, err := store.ResolveOrCreateThread(uctx, "feishu", "thread-1", "default", "claude")
	if err != nil || !created {
		t.Fatalf("ResolveOrCreateThread first = (%v, %v, %v)", s1, created, err)
	}
	if s1.Meta.Channel != "feishu" || s1.Meta.ThreadKey != "thread-1" {
		t.Fatalf("unexpected meta: %+v", s1.Meta)
	}

	s2, created, err := store.ResolveOrCreateThread(uctx, "feishu", "thread-1", "default", "claude")
	if err != nil || created || s2.Meta.ID != s1.Meta.ID {
		t.Fatalf("ResolveOrCreateThread second = (%v, %v, %v), want existing %s", s2, created, err, s1.Meta.ID)
	}

	s3, err := store.ResetThread(uctx, "feishu", "thread-1", "reviewer", "claude")
	if err != nil || s3.Meta.ID == s1.Meta.ID {
		t.Fatalf("ResetThread = (%v, %v), want fresh session", s3, err)
	}
	if id, ok := store.LookupThreadSessionID(uctx, "feishu", "thread-1"); !ok || id != s3.Meta.ID {
		t.Fatalf("LookupThreadSessionID = (%q, %v), want %q", id, ok, s3.Meta.ID)
	}

	// Old session remains preserved on disk for auditability.
	sums, err := store.List(uctx.User)
	if err != nil || len(sums) != 2 {
		t.Fatalf("expected 2 persisted sessions after reset, got %d (err=%v)", len(sums), err)
	}
}
