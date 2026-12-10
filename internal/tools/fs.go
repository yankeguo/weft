package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/session"
)

const (
	defaultReadLimit = 200
	maxReadLimit     = 1000
	maxReadLineChars = 2000
	maxDirEntries    = 200
)

var supportedImageMIMEs = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/webp": true,
	"image/gif":  true,
}

// openRegularFile opens path non-blockingly and verifies it is a regular file
// (preventing kernel hangs on FIFOs/named pipes or device nodes).
func openRegularFile(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s is a directory", path)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s is not a regular file", path)
	}
	return f, info, nil
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	f, info, err := openRegularFile(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, info, fmt.Errorf("file %s (%s) exceeds max allowed size (%s)", path, llm.FormatByteSize(info.Size()), llm.FormatByteSize(maxBytes))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, info, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, info, fmt.Errorf("file %s exceeds max allowed size (%s)", path, llm.FormatByteSize(maxBytes))
	}
	return data, info, nil
}

// LoadImageFile reads and validates a local image file, returning a normalized PartImage.
func LoadImageFile(path string) (llm.ContentPart, error) {
	data, _, err := readBoundedRegularFile(path, session.MaxAssetBytes)
	if err != nil {
		return llm.ContentPart{}, fmt.Errorf("read image %s: %w", path, err)
	}
	if len(data) == 0 {
		return llm.ContentPart{}, fmt.Errorf("image %s is empty", path)
	}
	mimeType, ok := sniffImageMIME(data)
	if !ok {
		detected := http.DetectContentType(data[:min(len(data), 512)])
		return llm.ContentPart{}, fmt.Errorf("unsupported or invalid image format %q for %s (supported: png, jpeg, webp, gif)", detected, path)
	}
	return llm.ImagePart(mimeType, data, filepath.Base(path)), nil
}

// sniffImageMIME detects supported image formats strictly from magic bytes.
func sniffImageMIME(data []byte) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	detected := http.DetectContentType(data[:min(len(data), 512)])
	if supportedImageMIMEs[detected] {
		return detected, true
	}
	return "", false
}

// ReadFileTool reads text files (with line slicing), directories, or image files (when model supports vision).
type ReadFileTool struct{}

func (t *ReadFileTool) Name() string { return "read_file" }
func (t *ReadFileTool) Description() string {
	return "Read a file from disk. Supports text files (with 1-based offset/limit line slicing), directory listings, and image files (PNG/JPEG/WebP/GIF) when the active model supports vision."
}
func (t *ReadFileTool) Mutating() bool { return false }
func (t *ReadFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": { "type": "string", "description": "File or directory path (relative to working directory or absolute)." },
    "offset": { "type": "integer", "description": "1-based starting line number for text files (default 1)." },
    "limit": { "type": "integer", "description": "Maximum number of lines to read (default 200, max 1000)." }
  },
  "required": ["path"]
}`)
}

func (t *ReadFileTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	_ = json.Unmarshal(args, &in)
	if in.Offset > 0 || in.Limit > 0 {
		return fmt.Sprintf("read_file %s (offset=%d limit=%d)", in.Path, in.Offset, in.Limit), ""
	}
	return fmt.Sprintf("read_file %s", in.Path), ""
}

func (t *ReadFileTool) Execute(_ context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return ErrorResult("path is required"), nil
	}

	var (
		info    os.FileInfo
		entries []os.DirEntry
		data    []byte
		base    string
	)
	if ectx.Sandbox != nil {
		var err error
		info, err = ectx.Sandbox.Stat("read", in.Path)
		if err != nil {
			return ErrorResult(fmt.Sprintf("cannot access %s: %v", in.Path, err)), nil
		}
		if info.IsDir() {
			entries, err = ectx.Sandbox.ReadDir(in.Path)
			if err != nil {
				return ErrorResult(fmt.Sprintf("read dir %s: %v", in.Path, err)), nil
			}
		} else {
			if !info.Mode().IsRegular() {
				return ErrorResult(fmt.Sprintf("%s is not a regular file", in.Path)), nil
			}
			if info.Size() > session.MaxAssetBytes {
				return ErrorResult(fmt.Sprintf("file %s (%s) exceeds max readable size (%s)", in.Path, llm.FormatByteSize(info.Size()), llm.FormatByteSize(session.MaxAssetBytes))), nil
			}
			data, err = ectx.Sandbox.ReadFile(in.Path, session.MaxAssetBytes)
			if err != nil {
				return ErrorResult(fmt.Sprintf("read file %s: %v", in.Path, err)), nil
			}
			base = filepath.Base(in.Path)
		}
	} else {
		absPath, err := ectx.ResolvePath("read", in.Path)
		if err != nil {
			return ErrorResult(err.Error()), nil
		}
		info, err = os.Stat(absPath)
		if err != nil {
			return ErrorResult(fmt.Sprintf("cannot access %s: %v", in.Path, err)), nil
		}
		if info.IsDir() {
			entries, err = os.ReadDir(absPath)
			if err != nil {
				return ErrorResult(fmt.Sprintf("read dir %s: %v", in.Path, err)), nil
			}
		} else {
			data, _, err = readBoundedRegularFile(absPath, session.MaxAssetBytes)
			if err != nil {
				return ErrorResult(fmt.Sprintf("read file %s: %v", in.Path, err)), nil
			}
			base = filepath.Base(absPath)
		}
	}

	if info.IsDir() {
		var names []string
		for _, e := range entries {
			n := e.Name()
			if e.IsDir() {
				n += "/"
			}
			names = append(names, n)
		}
		slices.Sort(names)
		total := len(names)
		shown := names
		suffix := ""
		if total > maxDirEntries {
			shown = names[:maxDirEntries]
			suffix = fmt.Sprintf("\n... (%d more entries; use glob to filter)", total-maxDirEntries)
		}
		return TextResult(fmt.Sprintf("Directory %s (%d entries):\n%s%s", in.Path, total, strings.Join(shown, "\n"), suffix)), nil
	}

	if mimeType, isImg := sniffImageMIME(data); isImg {
		modelName := "unknown"
		visionOK := false
		if ectx.Model != nil {
			modelName = ectx.Model.Name
			visionOK = ectx.Model.Vision
		}
		if !visionOK {
			return ErrorResult(fmt.Sprintf(
				"Image file %s (%s, %s) cannot be loaded because active model %q does not support vision (vision: false).",
				in.Path, mimeType, llm.FormatByteSize(int64(len(data))), modelName,
			)), nil
		}
		imgPart := llm.ImagePart(mimeType, data, base)
		return Result{
			Parts: []llm.ContentPart{
				llm.TextPart(fmt.Sprintf("Loaded image %s (%s, %s).", in.Path, mimeType, llm.FormatByteSize(int64(len(data))))),
				imgPart,
			},
		}, nil
	}

	// Check for non-image binary files (NUL byte in initial probe)
	probeLen := min(len(data), 8192)
	if bytes.IndexByte(data[:probeLen], 0) >= 0 {
		return ErrorResult(fmt.Sprintf("file %s appears to be a binary file (%s) and cannot be read as text", in.Path, llm.FormatByteSize(int64(len(data))))), nil
	}

	if len(data) == 0 {
		return TextResult(fmt.Sprintf("File: %s (empty, 0 lines)", in.Path)), nil
	}

	content := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	totalLines := len(lines)

	offset := in.Offset
	if offset <= 0 {
		offset = 1
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultReadLimit
	}
	if limit > maxReadLimit {
		limit = maxReadLimit
	}

	if offset > totalLines {
		return TextResult(fmt.Sprintf("File %s has %d lines; requested offset %d is past end of file.", in.Path, totalLines, offset)), nil
	}

	startIdx := offset - 1
	endIdx := min(startIdx+limit, totalLines)

	var sb strings.Builder
	fmt.Fprintf(&sb, "File: %s (lines %d-%d of %d)\n", in.Path, offset, endIdx, totalLines)
	for i := startIdx; i < endIdx; i++ {
		line := lines[i]
		if runes := []rune(line); len(runes) > maxReadLineChars {
			line = string(runes[:maxReadLineChars]) + "... [truncated]"
		}
		fmt.Fprintf(&sb, "%d | %s\n", i+1, line)
	}
	if endIdx < totalLines {
		fmt.Fprintf(&sb, "... (%d more lines; call read_file with offset=%d to continue)", totalLines-endIdx, endIdx+1)
	}
	return TextResult(sb.String()), nil
}

// WriteFileTool atomically writes content to a file, creating parent directories if needed.
type WriteFileTool struct{}

func (t *WriteFileTool) Name() string { return "write_file" }
func (t *WriteFileTool) Description() string {
	return "Create or overwrite a text file with the given content. Parent directories are created automatically."
}
func (t *WriteFileTool) Mutating() bool { return true }
func (t *WriteFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": { "type": "string", "description": "Target file path." },
    "content": { "type": "string", "description": "Full text content to write." }
  },
  "required": ["path", "content"]
}`)
}

func (t *WriteFileTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	_ = json.Unmarshal(args, &in)
	lines := countTextLines(in.Content)
	detail := ""
	if in.Content != "" {
		detail = truncatePreview(in.Content, 600)
	}
	return fmt.Sprintf("write_file %s (%d bytes, %d lines)", in.Path, len(in.Content), lines), detail
}

func (t *WriteFileTool) Execute(_ context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return ErrorResult("path is required"), nil
	}
	if in.Content == nil {
		return ErrorResult("content is required"), nil
	}
	content := *in.Content
	perm := os.FileMode(0o644)

	if ectx.Sandbox != nil {
		if existing, err := ectx.Sandbox.Stat("write", in.Path); err == nil && existing.Mode().IsRegular() {
			if p := existing.Mode().Perm(); p != 0 {
				perm = p
			}
		}
		if err := ectx.Sandbox.WriteFileAtomic(in.Path, []byte(content), perm); err != nil {
			return ErrorResult(fmt.Sprintf("write %s: %v", in.Path, err)), nil
		}
	} else {
		absPath, err := ectx.ResolvePath("write", in.Path)
		if err != nil {
			return ErrorResult(err.Error()), nil
		}
		if existing, err := os.Stat(absPath); err == nil && existing.Mode().IsRegular() {
			if p := existing.Mode().Perm(); p != 0 {
				perm = p
			}
		}
		if err := atomicWriteFile(absPath, []byte(content), perm); err != nil {
			return ErrorResult(fmt.Sprintf("write %s: %v", in.Path, err)), nil
		}
	}
	lines := countTextLines(content)
	return TextResult(fmt.Sprintf("Wrote %d bytes (%d lines) to %s.", len(content), lines, in.Path)), nil
}

func countTextLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(strings.TrimSuffix(s, "\n"), "\n") + 1
}

// EditFileTool performs exact text replacement inside an existing file.
type EditFileTool struct{}

func (t *EditFileTool) Name() string { return "edit_file" }
func (t *EditFileTool) Description() string {
	return "Replace exact text inside an existing file. By default old_text must match uniquely unless replace_all is true."
}
func (t *EditFileTool) Mutating() bool { return true }
func (t *EditFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": { "type": "string", "description": "Target file path." },
    "old_text": { "type": "string", "description": "Exact text to find." },
    "new_text": { "type": "string", "description": "Replacement text." },
    "replace_all": { "type": "boolean", "description": "Replace all occurrences instead of requiring a unique match." }
  },
  "required": ["path", "old_text", "new_text"]
}`)
}

func (t *EditFileTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Path       string `json:"path"`
		OldText    string `json:"old_text"`
		NewText    string `json:"new_text"`
		ReplaceAll bool   `json:"replace_all"`
	}
	_ = json.Unmarshal(args, &in)
	detail := fmt.Sprintf("--- old ---\n%s\n+++ new +++\n%s", truncatePreview(in.OldText, 300), truncatePreview(in.NewText, 300))
	return fmt.Sprintf("edit_file %s", in.Path), detail
}

func (t *EditFileTool) Execute(_ context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Path       string  `json:"path"`
		OldText    string  `json:"old_text"`
		NewText    *string `json:"new_text"`
		ReplaceAll bool    `json:"replace_all"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return ErrorResult("path is required"), nil
	}
	if in.OldText == "" {
		return ErrorResult("old_text must not be empty"), nil
	}
	if in.NewText == nil {
		return ErrorResult("new_text is required"), nil
	}
	newText := *in.NewText
	if in.OldText == newText {
		return ErrorResult("old_text and new_text are identical; no changes needed"), nil
	}

	var (
		absPath string
		info    os.FileInfo
		raw     []byte
	)
	if ectx.Sandbox != nil {
		var err error
		info, err = ectx.Sandbox.Stat("write", in.Path)
		if err != nil {
			return ErrorResult(fmt.Sprintf("cannot access %s: %v", in.Path, err)), nil
		}
		if info.IsDir() {
			return ErrorResult(fmt.Sprintf("%s is a directory, not a file", in.Path)), nil
		}
		raw, err = ectx.Sandbox.ReadFile(in.Path, session.MaxAssetBytes)
		if err != nil {
			return ErrorResult(fmt.Sprintf("read %s: %v", in.Path, err)), nil
		}
	} else {
		var err error
		absPath, err = ectx.ResolvePath("write", in.Path)
		if err != nil {
			return ErrorResult(err.Error()), nil
		}
		raw, info, err = readBoundedRegularFile(absPath, session.MaxAssetBytes)
		if err != nil {
			return ErrorResult(fmt.Sprintf("read %s: %v", in.Path, err)), nil
		}
	}
	if bytes.IndexByte(raw[:min(len(raw), 8192)], 0) >= 0 {
		return ErrorResult(fmt.Sprintf("file %s appears to be a binary file and cannot be edited as text", in.Path)), nil
	}

	orig := string(raw)
	oldText := in.OldText
	replText := newText
	count := strings.Count(orig, oldText)
	// ReadFileTool normalizes CRLF -> LF for display; support LF edits seamlessly on CRLF files
	// while preserving the file's CRLF line endings.
	if count == 0 && strings.Contains(orig, "\r\n") && !strings.Contains(oldText, "\r\n") && strings.Contains(oldText, "\n") {
		crlfOld := strings.ReplaceAll(oldText, "\n", "\r\n")
		if c := strings.Count(orig, crlfOld); c > 0 {
			oldText = crlfOld
			replText = strings.ReplaceAll(strings.ReplaceAll(newText, "\r\n", "\n"), "\n", "\r\n")
			count = c
		}
	}
	if count == 0 {
		return ErrorResult(fmt.Sprintf("old_text not found in %s", in.Path)), nil
	}
	if count > 1 && !in.ReplaceAll {
		return ErrorResult(fmt.Sprintf("old_text matched %d times in %s; include more surrounding context or set replace_all=true", count, in.Path)), nil
	}

	var updated string
	if in.ReplaceAll {
		updated = strings.ReplaceAll(orig, oldText, replText)
	} else {
		updated = strings.Replace(orig, oldText, replText, 1)
	}
	if ectx.Sandbox != nil {
		if err := ectx.Sandbox.WriteFileAtomic(in.Path, []byte(updated), info.Mode().Perm()); err != nil {
			return ErrorResult(fmt.Sprintf("write %s: %v", in.Path, err)), nil
		}
	} else {
		if err := atomicWriteFile(absPath, []byte(updated), info.Mode().Perm()); err != nil {
			return ErrorResult(fmt.Sprintf("write %s: %v", in.Path, err)), nil
		}
	}
	replaced := 1
	if in.ReplaceAll {
		replaced = count
	}
	return TextResult(fmt.Sprintf("Edited %s (%d replacement(s) applied).", in.Path, replaced)), nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".weft-write-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func truncatePreview(s string, maxChars int) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars]) + "..."
}

// SummarizeParts builds a concise single-line preview of tool output parts (text + image count).
func SummarizeParts(parts []llm.ContentPart, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 140
	}
	var text string
	imgCount := 0
	for _, p := range parts {
		switch p.Type {
		case llm.PartText:
			if text == "" {
				text = p.Text
			}
		case llm.PartImage:
			imgCount++
		}
	}
	s := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", " "), "\n", " "))
	s = truncatePreview(s, maxChars)
	if imgCount > 0 {
		label := fmt.Sprintf("+%d image", imgCount)
		if imgCount > 1 {
			label += "s"
		}
		if s != "" {
			s += " (" + label + ")"
		} else {
			s = label
		}
	}
	if s == "" {
		return "(empty)"
	}
	return s
}
