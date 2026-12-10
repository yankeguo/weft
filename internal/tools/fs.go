package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/session"
)

const (
	defaultReadLimit = 200
	maxReadLimit     = 1000
	maxReadLineChars = 2000
)

var supportedImageMIMEs = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/webp": true,
	"image/gif":  true,
}

var imageExtensions = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
}

// LoadImageFile reads and validates a local image file, returning a normalized PartImage.
func LoadImageFile(path string) (llm.ContentPart, error) {
	info, err := os.Stat(path)
	if err != nil {
		return llm.ContentPart{}, fmt.Errorf("stat image %s: %w", path, err)
	}
	if info.IsDir() {
		return llm.ContentPart{}, fmt.Errorf("%s is a directory, not an image", path)
	}
	if info.Size() == 0 {
		return llm.ContentPart{}, fmt.Errorf("image %s is empty", path)
	}
	if info.Size() > session.MaxAssetBytes {
		return llm.ContentPart{}, fmt.Errorf("image %s (%s) exceeds max allowed size (%s)", path, llm.FormatByteSize(info.Size()), llm.FormatByteSize(session.MaxAssetBytes))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return llm.ContentPart{}, fmt.Errorf("read image %s: %w", path, err)
	}
	mimeType := detectImageMIME(path, data)
	if !supportedImageMIMEs[mimeType] {
		return llm.ContentPart{}, fmt.Errorf("unsupported image format %q for %s (supported: png, jpeg, webp, gif)", mimeType, path)
	}
	return llm.ImagePart(mimeType, data, filepath.Base(path)), nil
}

func detectImageMIME(path string, data []byte) string {
	sniffLen := min(len(data), 512)
	detected := http.DetectContentType(data[:sniffLen])
	if supportedImageMIMEs[detected] {
		return detected
	}
	if extMIME, ok := imageExtensions[strings.ToLower(filepath.Ext(path))]; ok {
		return extMIME
	}
	return detected
}

func isLikelyImage(path string, data []byte) (string, bool) {
	sniffLen := min(len(data), 512)
	detected := http.DetectContentType(data[:sniffLen])
	if supportedImageMIMEs[detected] {
		return detected, true
	}
	if extMIME, ok := imageExtensions[strings.ToLower(filepath.Ext(path))]; ok {
		return extMIME, true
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
			if info.Size() > session.MaxAssetBytes {
				return ErrorResult(fmt.Sprintf("file %s (%s) exceeds max readable size (%s)", in.Path, llm.FormatByteSize(info.Size()), llm.FormatByteSize(session.MaxAssetBytes))), nil
			}
			data, err = os.ReadFile(absPath)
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
		return TextResult(fmt.Sprintf("Directory %s (%d entries):\n%s", in.Path, len(names), strings.Join(names, "\n"))), nil
	}

	if mimeType, isImg := isLikelyImage(in.Path, data); isImg {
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

	content := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(content, "\n")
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
	lines := strings.Count(in.Content, "\n") + 1
	return fmt.Sprintf("write_file %s (%d bytes, %d lines)", in.Path, len(in.Content), lines), ""
}

func (t *WriteFileTool) Execute(_ context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return ErrorResult("path is required"), nil
	}
	if ectx.Sandbox != nil {
		if err := ectx.Sandbox.WriteFileAtomic(in.Path, []byte(in.Content), 0o644); err != nil {
			return ErrorResult(fmt.Sprintf("write %s: %v", in.Path, err)), nil
		}
	} else {
		absPath, err := ectx.ResolvePath("write", in.Path)
		if err != nil {
			return ErrorResult(err.Error()), nil
		}
		if err := atomicWriteFile(absPath, []byte(in.Content), 0o644); err != nil {
			return ErrorResult(fmt.Sprintf("write %s: %v", in.Path, err)), nil
		}
	}
	lines := strings.Count(in.Content, "\n") + 1
	return TextResult(fmt.Sprintf("Wrote %d bytes (%d lines) to %s.", len(in.Content), lines, in.Path)), nil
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
		Path       string `json:"path"`
		OldText    string `json:"old_text"`
		NewText    string `json:"new_text"`
		ReplaceAll bool   `json:"replace_all"`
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
		info, err = os.Stat(absPath)
		if err != nil {
			return ErrorResult(fmt.Sprintf("cannot access %s: %v", in.Path, err)), nil
		}
		raw, err = os.ReadFile(absPath)
		if err != nil {
			return ErrorResult(fmt.Sprintf("read %s: %v", in.Path, err)), nil
		}
	}
	orig := string(raw)
	count := strings.Count(orig, in.OldText)
	if count == 0 {
		return ErrorResult(fmt.Sprintf("old_text not found in %s", in.Path)), nil
	}
	if count > 1 && !in.ReplaceAll {
		return ErrorResult(fmt.Sprintf("old_text matched %d times in %s; include more surrounding context or set replace_all=true", count, in.Path)), nil
	}

	var updated string
	if in.ReplaceAll {
		updated = strings.ReplaceAll(orig, in.OldText, in.NewText)
	} else {
		updated = strings.Replace(orig, in.OldText, in.NewText, 1)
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
