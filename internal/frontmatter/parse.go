package frontmatter

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"go.yaml.in/yaml/v4"
)

var (
	utf8BOM = []byte{0xEF, 0xBB, 0xBF}

	// ErrUnclosed indicates an opening "---" delimiter without a matching closing delimiter.
	ErrUnclosed = errors.New("unclosed front matter delimiter")
)

// Parse splits a Markdown document into its YAML front matter block and Markdown body.
// If the document does not start with a "---" front matter fence, hasFrontMatter is false
// and body contains the full normalized document.
func Parse(raw []byte) (fm []byte, body string, hasFrontMatter bool, err error) {
	raw = bytes.TrimPrefix(raw, utf8BOM)
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")

	lines := strings.Split(normalized, "\n")
	if len(lines) == 0 || !isOpenDelimiter(lines[0]) {
		return nil, normalized, false, nil
	}

	closingIdx := -1
	for i := 1; i < len(lines); i++ {
		if isCloseDelimiter(lines[i]) {
			closingIdx = i
			break
		}
	}
	if closingIdx == -1 {
		return nil, "", false, ErrUnclosed
	}

	fmStr := strings.Join(lines[1:closingIdx], "\n")
	bodyStr := ""
	if closingIdx+1 < len(lines) {
		bodyStr = strings.Join(lines[closingIdx+1:], "\n")
	}
	bodyStr = strings.TrimLeft(bodyStr, "\n")
	return []byte(fmStr), bodyStr, true, nil
}

// Decode parses front matter and unmarshals the YAML block into T.
func Decode[T any](raw []byte) (meta T, body string, hasFrontMatter bool, err error) {
	fm, body, hasFrontMatter, err := Parse(raw)
	if err != nil {
		return meta, "", false, err
	}
	if !hasFrontMatter || len(bytes.TrimSpace(fm)) == 0 {
		return meta, body, hasFrontMatter, nil
	}
	if err := yaml.Unmarshal(fm, &meta); err != nil {
		return meta, "", true, fmt.Errorf("parse YAML front matter: %w", err)
	}
	return meta, body, true, nil
}

func isOpenDelimiter(line string) bool {
	return strings.TrimRight(line, " \t") == "---"
}

func isCloseDelimiter(line string) bool {
	trimmed := strings.TrimRight(line, " \t")
	return trimmed == "---" || trimmed == "..."
}
