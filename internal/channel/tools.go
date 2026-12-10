package channel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"path/filepath"
	"strings"

	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

const maxHistoryOutputBytes = 32 * 1024

// FileSender is implemented by channels that can upload and deliver files to the active chat.
type FileSender interface {
	SendFile(ctx context.Context, filename string, data []byte, mimeType string) (string, error)
}

// PathAwareFileSender is optionally implemented by a FileSender that also wants the
// normalized workspace-relative slash path (e.g. "out/report.txt") for download URLs
// or structured delivery events.
type PathAwareFileSender interface {
	SendFileWithPath(ctx context.Context, workspacePath, filename string, data []byte, mimeType string) (string, error)
}

// ImageSender is implemented by channels that can upload and deliver images to the active chat.
type ImageSender interface {
	SendImage(ctx context.Context, filename string, data []byte, mimeType string) (string, error)
}

// PathAwareImageSender is optionally implemented by an ImageSender that also wants the
// normalized workspace-relative slash path for download URLs or structured delivery events.
type PathAwareImageSender interface {
	SendImageWithPath(ctx context.Context, workspacePath, filename string, data []byte, mimeType string) (string, error)
}

// HistoryMessage represents a normalized historical message returned by HistoryReader.
type HistoryMessage struct {
	MessageID string
	Sender    string
	Timestamp string
	Text      string
}

// HistoryReader is implemented by channels that can read recent chat/thread messages.
type HistoryReader interface {
	ReadHistory(ctx context.Context, limit int) ([]HistoryMessage, error)
}

// Reactor is implemented by channels that can attach emoji reactions to messages.
type Reactor interface {
	React(ctx context.Context, messageID, emoji string) error
}

// CommonToolHandlers wires whichever narrow capability interfaces a channel supports.
// Nil handlers simply omit the corresponding tool from the LLM's tool list.
type CommonToolHandlers struct {
	FileSender       FileSender
	ImageSender      ImageSender
	HistoryReader    HistoryReader
	Reactor          Reactor
	DefaultMessageID string
}

// BuildCommonTools constructs the capability-matched common channel__* tools for a turn.
func BuildCommonTools(h CommonToolHandlers) []tools.Tool {
	var out []tools.Tool
	if h.FileSender != nil {
		out = append(out, &sendFileTool{sender: h.FileSender})
	}
	if h.ImageSender != nil {
		out = append(out, &sendImageTool{sender: h.ImageSender})
	}
	if h.HistoryReader != nil {
		out = append(out, &readHistoryTool{reader: h.HistoryReader})
	}
	if h.Reactor != nil {
		out = append(out, &reactTool{reactor: h.Reactor, defaultMsgID: h.DefaultMessageID})
	}
	return out
}

type sendFileTool struct {
	sender FileSender
}

func (t *sendFileTool) Name() string { return "channel__send_file" }
func (t *sendFileTool) Description() string {
	return "Send a file from the user's workspace directly to the current chat conversation."
}
func (t *sendFileTool) Mutating() bool { return false }
func (t *sendFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": { "type": "string", "description": "Workspace-relative path of the file to send." },
    "filename": { "type": "string", "description": "Optional display filename override." }
  },
  "required": ["path"]
}`)
}
func (t *sendFileTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(args, &in)
	return fmt.Sprintf("channel__send_file %s", in.Path), ""
}
func (t *sendFileTool) Execute(ctx context.Context, ectx *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Path     string `json:"path"`
		Filename string `json:"filename"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	p := strings.TrimSpace(in.Path)
	if p == "" {
		return tools.ErrorResult("path is required"), nil
	}
	data, relSlash, err := readSandboxedFile(ectx, p)
	if err != nil {
		return tools.ErrorResult(err.Error()), nil
	}
	filename := sanitizeOutboundFilename(in.Filename, filepath.Base(p))
	mimeType := http.DetectContentType(data[:min(len(data), 512)])
	var detail string
	if ps, ok := t.sender.(PathAwareFileSender); ok {
		detail, err = ps.SendFileWithPath(ctx, relSlash, filename, data, mimeType)
	} else {
		detail, err = t.sender.SendFile(ctx, filename, data, mimeType)
	}
	if err != nil {
		return tools.ErrorResult(fmt.Sprintf("send file %s: %v", filename, err)), nil
	}
	if detail != "" {
		return tools.TextResult(detail), nil
	}
	return tools.TextResult(fmt.Sprintf("Sent file %s (%s) to the current chat.", filename, llm.FormatByteSize(int64(len(data))))), nil
}

type sendImageTool struct {
	sender ImageSender
}

func (t *sendImageTool) Name() string { return "channel__send_image" }
func (t *sendImageTool) Description() string {
	return "Send an image file (PNG/JPEG/WebP/GIF) from the user's workspace directly to the current chat."
}
func (t *sendImageTool) Mutating() bool { return false }
func (t *sendImageTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": { "type": "string", "description": "Workspace-relative path of the image file to send." }
  },
  "required": ["path"]
}`)
}
func (t *sendImageTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(args, &in)
	return fmt.Sprintf("channel__send_image %s", in.Path), ""
}
func (t *sendImageTool) Execute(ctx context.Context, ectx *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	p := strings.TrimSpace(in.Path)
	if p == "" {
		return tools.ErrorResult("path is required"), nil
	}
	data, relSlash, err := readSandboxedFile(ectx, p)
	if err != nil {
		return tools.ErrorResult(err.Error()), nil
	}
	mimeType := http.DetectContentType(data[:min(len(data), 512)])
	if !strings.HasPrefix(mimeType, "image/") {
		return tools.ErrorResult(fmt.Sprintf("file %s is %s, not a supported image", p, mimeType)), nil
	}
	filename := sanitizeOutboundFilename("", filepath.Base(p))
	var detail string
	if ps, ok := t.sender.(PathAwareImageSender); ok {
		detail, err = ps.SendImageWithPath(ctx, relSlash, filename, data, mimeType)
	} else {
		detail, err = t.sender.SendImage(ctx, filename, data, mimeType)
	}
	if err != nil {
		return tools.ErrorResult(fmt.Sprintf("send image %s: %v", filename, err)), nil
	}
	if detail != "" {
		return tools.TextResult(detail), nil
	}
	return tools.TextResult(fmt.Sprintf("Sent image %s (%s, %s) to the current chat.", filename, mimeType, llm.FormatByteSize(int64(len(data))))), nil
}

type readHistoryTool struct {
	reader HistoryReader
}

func (t *readHistoryTool) Name() string { return "channel__read_history" }
func (t *readHistoryTool) Description() string {
	return "Read recent messages from the current chat or thread for additional conversation context."
}
func (t *readHistoryTool) Mutating() bool { return false }
func (t *readHistoryTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "limit": { "type": "integer", "description": "Maximum number of recent messages to fetch (default 20, max 50)." }
  }
}`)
}
func (t *readHistoryTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Limit int `json:"limit"`
	}
	_ = json.Unmarshal(args, &in)
	if in.Limit > 0 {
		return fmt.Sprintf("channel__read_history (limit=%d)", in.Limit), ""
	}
	return "channel__read_history", ""
}
func (t *readHistoryTool) Execute(ctx context.Context, _ *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Limit int `json:"limit"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return tools.ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
		}
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	msgs, err := t.reader.ReadHistory(ctx, limit)
	if err != nil {
		return tools.ErrorResult(fmt.Sprintf("read history: %v", err)), nil
	}
	if len(msgs) == 0 {
		return tools.TextResult("(no recent messages found)"), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Recent %d message(s):\n", len(msgs))
	for _, m := range msgs {
		sender := m.Sender
		if sender == "" {
			sender = "unknown"
		}
		if m.Timestamp != "" {
			fmt.Fprintf(&sb, "[%s] %s (%s): %s\n", m.Timestamp, sender, m.MessageID, m.Text)
		} else {
			fmt.Fprintf(&sb, "%s (%s): %s\n", sender, m.MessageID, m.Text)
		}
	}
	out := strings.TrimSpace(sb.String())
	if len(out) > maxHistoryOutputBytes {
		const suffix = "\n... [history truncated at 32 KiB]"
		out = TruncateUTF8Bytes(out, maxHistoryOutputBytes-len(suffix)) + suffix
	}
	return tools.TextResult(out), nil
}

type reactTool struct {
	reactor      Reactor
	defaultMsgID string
}

func (t *reactTool) Name() string { return "channel__react" }
func (t *reactTool) Description() string {
	return "Add an emoji reaction to the current user message (e.g. THUMBSUP, OK, DONE, SMILE)."
}
func (t *reactTool) Mutating() bool { return false }
func (t *reactTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "emoji": { "type": "string", "description": "Platform emoji key (e.g. THUMBSUP, OK, DONE, EYES, SMILE)." },
    "message_id": { "type": "string", "description": "Optional target message ID within the current chat (defaults to triggering message)." }
  },
  "required": ["emoji"]
}`)
}
func (t *reactTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Emoji string `json:"emoji"`
	}
	_ = json.Unmarshal(args, &in)
	return fmt.Sprintf("channel__react %s", in.Emoji), ""
}
func (t *reactTool) Execute(ctx context.Context, _ *tools.ExecContext, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Emoji     string `json:"emoji"`
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	emoji := strings.TrimSpace(in.Emoji)
	if emoji == "" {
		return tools.ErrorResult("emoji is required"), nil
	}
	msgID := strings.TrimSpace(in.MessageID)
	if msgID == "" {
		msgID = t.defaultMsgID
	}
	if msgID == "" {
		return tools.ErrorResult("no target message_id available"), nil
	}
	if err := t.reactor.React(ctx, msgID, emoji); err != nil {
		return tools.ErrorResult(fmt.Sprintf("add reaction %s: %v", emoji, err)), nil
	}
	return tools.TextResult(fmt.Sprintf("Added reaction %s to message %s.", emoji, msgID)), nil
}

func readSandboxedFile(ectx *tools.ExecContext, rawPath string) ([]byte, string, error) {
	if ectx == nil || ectx.Sandbox == nil {
		return nil, "", fmt.Errorf("sandboxed filesystem is required to send workspace files")
	}
	// Reject paths escaping workspace (including read-only skills) so channel file tools
	// can only deliver files from the user's own workspace.
	cleaned := filepath.Clean(rawPath)
	if filepath.IsAbs(cleaned) {
		workDir := ectx.Sandbox.WorkDir()
		rel, ok := workspaceRelPath(workDir, cleaned)
		if !ok {
			if evalWork, err := filepath.EvalSymlinks(workDir); err == nil && evalWork != workDir {
				rel, ok = workspaceRelPath(evalWork, cleaned)
			}
		}
		if !ok {
			return nil, "", fmt.Errorf("access denied: %q must be inside user workspace", rawPath)
		}
		cleaned = rel
	} else if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return nil, "", fmt.Errorf("access denied: %q escapes user workspace", rawPath)
	}
	data, err := ectx.Sandbox.ReadFile(cleaned, session.MaxAssetBytes)
	if err != nil {
		return nil, "", fmt.Errorf("read workspace file %s: %w", rawPath, err)
	}
	if len(data) == 0 {
		return nil, "", fmt.Errorf("workspace file %s is empty", rawPath)
	}
	return data, filepath.ToSlash(cleaned), nil
}

func workspaceRelPath(base, target string) (string, bool) {
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// sanitizeOutboundFilename strips directory components, CRLF/quotes/control characters,
// and leading dots so LLM-supplied filenames cannot inject HTTP multipart headers.
func sanitizeOutboundFilename(raw, fallback string) string {
	for _, candidate := range []string{raw, fallback} {
		s := strings.ReplaceAll(strings.TrimSpace(candidate), "\\", "/")
		s = path.Base(s)
		if s == "" || s == "." || s == ".." || s == "/" {
			continue
		}
		var sb strings.Builder
		sb.Grow(len(s))
		for _, r := range s {
			if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '"' || r == '\'' || r == ';' {
				sb.WriteByte('_')
				continue
			}
			sb.WriteRune(r)
		}
		out := strings.TrimSpace(sb.String())
		for strings.HasPrefix(out, ".") {
			out = strings.TrimPrefix(out, ".")
			out = strings.TrimSpace(out)
		}
		if out == "" {
			continue
		}
		runes := []rune(out)
		if len(runes) > 180 {
			ext := path.Ext(out)
			extRunes := []rune(ext)
			if len(extRunes) > 20 {
				extRunes = nil
			}
			out = string(runes[:180-len(extRunes)]) + string(extRunes)
		}
		return out
	}
	return "file.bin"
}
