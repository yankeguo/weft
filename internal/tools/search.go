package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	defaultGlobLimit = 200
	defaultGrepLimit = 100
	maxGrepLimit     = 500
	maxGrepLineLen   = 300
	maxGrepFileBytes = 16 * 1024 * 1024
)

var defaultIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
}

// GlobTool finds files matching a glob pattern (supporting ** recursive wildcards).
type GlobTool struct{}

func (t *GlobTool) Name() string { return "glob" }
func (t *GlobTool) Description() string {
	return "Find files matching a glob pattern (supports * and ** recursive wildcards)."
}
func (t *GlobTool) Mutating() bool { return false }
func (t *GlobTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": { "type": "string", "description": "Glob pattern such as '**/*.go' or 'models/*.md'." },
    "path": { "type": "string", "description": "Optional base directory to search (defaults to working directory)." }
  },
  "required": ["pattern"]
}`)
}

func (t *GlobTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	_ = json.Unmarshal(args, &in)
	if in.Path != "" {
		return fmt.Sprintf("glob %q in %s", in.Pattern, in.Path), ""
	}
	return fmt.Sprintf("glob %q", in.Pattern), ""
}

func (t *GlobTool) Execute(ctx context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if strings.TrimSpace(in.Pattern) == "" {
		return ErrorResult("pattern is required"), nil
	}
	pattern := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(in.Pattern), "./"))
	if err := validateGlobPattern(pattern); err != nil {
		return ErrorResult(fmt.Sprintf("invalid glob pattern %q: %v", in.Pattern, err)), nil
	}
	var matches []string
	truncated := false

	if ectx.Sandbox != nil {
		if _, err := ectx.Sandbox.Stat("read", in.Path); err != nil {
			return ErrorResult(fmt.Sprintf("cannot access %s: %v", in.Path, err)), nil
		}
		_ = ectx.Sandbox.Walk(in.Path, func(relSlash string, d fs.DirEntry, _ func() (*os.File, error)) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() {
				if defaultIgnoredDirs[d.Name()] && !strings.HasPrefix(pattern, d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if matchGlob(pattern, relSlash) {
				if len(matches) >= defaultGlobLimit {
					truncated = true
					return fs.SkipAll
				}
				matches = append(matches, relSlash)
			}
			return nil
		})
	} else {
		baseDir, err := ectx.ResolvePath("read", in.Path)
		if err != nil {
			return ErrorResult(err.Error()), nil
		}
		if _, err := os.Stat(baseDir); err != nil {
			return ErrorResult(fmt.Sprintf("cannot access %s: %v", in.Path, err)), nil
		}
		_ = filepath.WalkDir(baseDir, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p != baseDir && defaultIgnoredDirs[d.Name()] && !strings.HasPrefix(pattern, d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				if d.Type()&fs.ModeSymlink == 0 {
					return nil
				}
				if st, serr := os.Stat(p); serr != nil || st.IsDir() || !st.Mode().IsRegular() {
					return nil
				}
			}
			rel, err := filepath.Rel(baseDir, p)
			if err != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if matchGlob(pattern, relSlash) {
				if len(matches) >= defaultGlobLimit {
					truncated = true
					return fs.SkipAll
				}
				matches = append(matches, relSlash)
			}
			return nil
		})
	}

	if cerr := ctx.Err(); cerr != nil {
		return ErrorResult("[glob interrupted]"), cerr
	}

	slices.Sort(matches)
	if len(matches) == 0 {
		return TextResult(fmt.Sprintf("No files matched pattern %q.", in.Pattern)), nil
	}
	out := strings.Join(matches, "\n")
	if truncated {
		out += fmt.Sprintf("\n... (truncated at %d results)", defaultGlobLimit)
	}
	return TextResult(out), nil
}

func validateGlobPattern(pattern string) error {
	for _, seg := range strings.Split(pattern, "/") {
		if seg == "" || seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return err
		}
	}
	return nil
}

// matchGlob matches a slash-separated relative path against a glob supporting "**".
func matchGlob(pattern, name string) bool {
	patSegs := strings.Split(pattern, "/")
	nameSegs := strings.Split(name, "/")
	return matchSegments(patSegs, nameSegs)
}

// matchSegments runs polynomial dynamic programming matching to avoid exponential
// backtracking on patterns with multiple "**" wildcards.
func matchSegments(pat, name []string) bool {
	pLen, nLen := len(pat), len(name)
	dp := make([]bool, nLen+1)
	next := make([]bool, nLen+1)
	dp[0] = true

	for pi := 0; pi < pLen; pi++ {
		clear(next)
		p := pat[pi]
		if p == "**" {
			matched := false
			for ni := 0; ni <= nLen; ni++ {
				if dp[ni] {
					matched = true
				}
				next[ni] = matched
			}
		} else {
			for ni := 0; ni < nLen; ni++ {
				if !dp[ni] {
					continue
				}
				if ok, err := path.Match(p, name[ni]); err == nil && ok {
					next[ni+1] = true
				}
			}
		}
		dp, next = next, dp
	}
	return dp[nLen]
}

// GrepTool searches text files using Go regular expressions.
type GrepTool struct{}

func (t *GrepTool) Name() string { return "grep" }
func (t *GrepTool) Description() string {
	return "Search text files using a regular expression and return matching file:line:text entries."
}
func (t *GrepTool) Mutating() bool { return false }
func (t *GrepTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": { "type": "string", "description": "Regular expression to search for." },
    "path": { "type": "string", "description": "Optional file or directory to search (defaults to working directory)." },
    "glob": { "type": "string", "description": "Optional filename/path glob filter (e.g. '*.go' or '**/*.md')." },
    "ignore_case": { "type": "boolean", "description": "Case-insensitive search." },
    "max_results": { "type": "integer", "description": "Maximum matches to return (default 100, max 500)." }
  },
  "required": ["pattern"]
}`)
}

func (t *GrepTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Glob    string `json:"glob"`
	}
	_ = json.Unmarshal(args, &in)
	var parts []string
	parts = append(parts, fmt.Sprintf("grep %q", in.Pattern))
	if in.Path != "" {
		parts = append(parts, "in "+in.Path)
	}
	if in.Glob != "" {
		parts = append(parts, "("+in.Glob+")")
	}
	return strings.Join(parts, " "), ""
}

func (t *GrepTool) Execute(ctx context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Glob       string `json:"glob"`
		IgnoreCase bool   `json:"ignore_case"`
		MaxResults int    `json:"max_results"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if in.Pattern == "" {
		return ErrorResult("pattern is required"), nil
	}
	expr := in.Pattern
	if in.IgnoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return ErrorResult(fmt.Sprintf("invalid regex %q: %v", in.Pattern, err)), nil
	}

	globPat := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(in.Glob), "./"))
	if globPat != "" {
		if err := validateGlobPattern(globPat); err != nil {
			return ErrorResult(fmt.Sprintf("invalid glob filter %q: %v", in.Glob, err)), nil
		}
	}

	limit := in.MaxResults
	if limit <= 0 {
		limit = defaultGrepLimit
	}
	if limit > maxGrepLimit {
		limit = maxGrepLimit
	}

	var results []string
	truncated := false
	scannerBuf := make([]byte, 0, 64*1024)

	scanOpenFile := func(f *os.File, displayPath string) error {
		defer f.Close()

		if info, err := f.Stat(); err == nil {
			if !info.Mode().IsRegular() || info.Size() > maxGrepFileBytes {
				return nil
			}
		}

		// Probe for binary files (8 KiB matching ReadFileTool).
		var probe [8192]byte
		n, _ := f.Read(probe[:])
		if bytes.IndexByte(probe[:n], 0) >= 0 {
			return nil
		}
		if _, err := f.Seek(0, 0); err != nil {
			return nil
		}

		scanner := bufio.NewScanner(f)
		scanner.Buffer(scannerBuf, 1024*1024)
		lineNum := 0
		for scanner.Scan() {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lineNum++
			line := scanner.Text()
			if re.MatchString(line) {
				if runes := []rune(line); len(runes) > maxGrepLineLen {
					line = string(runes[:maxGrepLineLen]) + "..."
				}
				results = append(results, fmt.Sprintf("%s:%d:%s", displayPath, lineNum, line))
				if len(results) >= limit {
					truncated = true
					return fs.SkipAll
				}
			}
		}
		return nil
	}

	matchesGlobFilter := func(relSlash, baseName string) bool {
		if globPat == "" {
			return true
		}
		if matchGlob(globPat, relSlash) {
			return true
		}
		if !strings.Contains(globPat, "/") {
			if ok, err := path.Match(globPat, baseName); err == nil && ok {
				return true
			}
		}
		return false
	}

	if ectx.Sandbox != nil {
		info, err := ectx.Sandbox.Stat("read", in.Path)
		if err != nil {
			return ErrorResult(fmt.Sprintf("cannot access %s: %v", in.Path, err)), nil
		}
		if !info.IsDir() {
			f, display, err := ectx.Sandbox.OpenRead(in.Path)
			if err != nil {
				return ErrorResult(fmt.Sprintf("cannot open %s: %v", in.Path, err)), nil
			}
			_ = scanOpenFile(f, display)
		} else {
			_ = ectx.Sandbox.Walk(in.Path, func(relSlash string, d fs.DirEntry, open func() (*os.File, error)) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if d.IsDir() {
					if defaultIgnoredDirs[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				if !matchesGlobFilter(relSlash, d.Name()) {
					return nil
				}
				f, err := open()
				if err != nil {
					return nil
				}
				return scanOpenFile(f, relSlash)
			})
		}
	} else {
		targetPath, err := ectx.ResolvePath("read", in.Path)
		if err != nil {
			return ErrorResult(err.Error()), nil
		}
		info, err := os.Stat(targetPath)
		if err != nil {
			return ErrorResult(fmt.Sprintf("cannot access %s: %v", in.Path, err)), nil
		}
		if !info.IsDir() {
			rel, err := filepath.Rel(ectx.WorkDir, targetPath)
			if err != nil || strings.HasPrefix(rel, "..") {
				rel = targetPath
			}
			f, _, err := openRegularFile(targetPath)
			if err != nil {
				return ErrorResult(fmt.Sprintf("cannot open %s: %v", in.Path, err)), nil
			}
			_ = scanOpenFile(f, filepath.ToSlash(rel))
		} else {
			_ = filepath.WalkDir(targetPath, func(p string, d fs.DirEntry, err error) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil {
					return nil
				}
				if d.IsDir() {
					if p != targetPath && defaultIgnoredDirs[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				if !d.Type().IsRegular() && d.Type()&fs.ModeSymlink == 0 {
					return nil
				}
				rel, err := filepath.Rel(targetPath, p)
				if err != nil {
					return nil
				}
				relSlash := filepath.ToSlash(rel)
				if !matchesGlobFilter(relSlash, d.Name()) {
					return nil
				}
				f, _, err := openRegularFile(p)
				if err != nil {
					return nil
				}
				return scanOpenFile(f, relSlash)
			})
		}
	}

	if cerr := ctx.Err(); cerr != nil {
		return ErrorResult("[grep interrupted]"), cerr
	}

	if len(results) == 0 {
		return TextResult(fmt.Sprintf("No matches found for %q.", in.Pattern)), nil
	}
	out := strings.Join(results, "\n")
	if truncated {
		out += fmt.Sprintf("\n... (truncated at %d matches)", limit)
	}
	return TextResult(out), nil
}
