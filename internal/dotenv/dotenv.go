package dotenv

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
)

// Parse reads KEY=VALUE pairs from a .env stream without mutating os.Environ.
func Parse(r io.Reader) (map[string]string, error) {
	result := make(map[string]string)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		text := scanner.Text()
		if lineNum == 1 {
			text = strings.TrimPrefix(text, "\xef\xbb\xbf")
		}
		line := strings.TrimSpace(text)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") || strings.HasPrefix(line, "export\t") {
			line = strings.TrimSpace(line[len("export"):])
		}

		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("line %d: invalid dotenv entry", lineNum)
		}
		key := strings.TrimSpace(line[:eq])
		valRaw := strings.TrimSpace(line[eq+1:])
		if key == "" {
			return nil, fmt.Errorf("line %d: empty key", lineNum)
		}
		if !isValidDotenvKey(key) {
			return nil, fmt.Errorf("line %d: invalid key name", lineNum)
		}

		val, err := parseValue(valRaw)
		if err != nil {
			return nil, fmt.Errorf("line %d (%s): %w", lineNum, key, err)
		}
		result[key] = val
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// LoadFile parses a .env file if it exists. Missing files return an empty map and nil error.
func LoadFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	defer f.Close()
	return Parse(f)
}

// LoadFiles merges multiple .env files in ascending precedence order (later files win).
func LoadFiles(paths ...string) (map[string]string, error) {
	merged := make(map[string]string)
	for _, p := range paths {
		if p == "" {
			continue
		}
		m, err := LoadFile(p)
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", p, err)
		}
		maps.Copy(merged, m)
	}
	return merged, nil
}

// Lookup returns a lookup function checking OS environment first, then the dotenv map.
func Lookup(dotenvMap map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		if v, ok := os.LookupEnv(key); ok {
			return v, true
		}
		if dotenvMap != nil {
			if v, ok := dotenvMap[key]; ok {
				return v, true
			}
		}
		return "", false
	}
}

// Expand replaces ${VAR}, ${VAR:-default}, and ${VAR-default} occurrences using lookup.
// Escaped "$$" becomes a single "$". Missing variables without a default are reported
// in missing (deduplicated in encounter order) and expand to "".
func Expand(input string, lookup func(string) (string, bool)) (string, []string) {
	if !strings.ContainsRune(input, '$') {
		return input, nil
	}
	var out strings.Builder
	out.Grow(len(input))

	var missing []string
	seenMissing := make(map[string]struct{})

	for i := 0; i < len(input); {
		if input[i] != '$' {
			out.WriteByte(input[i])
			i++
			continue
		}
		if i+1 < len(input) && input[i+1] == '$' {
			out.WriteByte('$')
			i += 2
			continue
		}
		if i+1 < len(input) && input[i+1] == '{' {
			end := strings.IndexByte(input[i+2:], '}')
			if end != -1 {
				expr := input[i+2 : i+2+end]
				val, missName := evalExpr(expr, lookup)
				if missName != "" {
					if _, dup := seenMissing[missName]; !dup {
						seenMissing[missName] = struct{}{}
						missing = append(missing, missName)
					}
				}
				out.WriteString(val)
				i += 2 + end + 1
				continue
			}
		}
		out.WriteByte(input[i])
		i++
	}
	return out.String(), missing
}

func evalExpr(expr string, lookup func(string) (string, bool)) (string, string) {
	if idx := strings.IndexByte(expr, '-'); idx >= 0 {
		if idx > 0 && expr[idx-1] == ':' {
			name := strings.TrimSpace(expr[:idx-1])
			def := expr[idx+1:]
			if lookup != nil {
				if v, ok := lookup(name); ok && v != "" {
					return v, ""
				}
			}
			return def, ""
		}
		name := strings.TrimSpace(expr[:idx])
		def := expr[idx+1:]
		if lookup != nil {
			if v, ok := lookup(name); ok {
				return v, ""
			}
		}
		return def, ""
	}

	name := strings.TrimSpace(expr)
	if name == "" {
		return "", ""
	}
	if lookup != nil {
		if v, ok := lookup(name); ok {
			return v, ""
		}
	}
	return "", name
}

func validateQuoteTail(tail string) error {
	trimmed := strings.TrimSpace(tail)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return nil
	}
	return errors.New("unexpected trailing characters after closing quote")
}

func isValidDotenvKey(key string) bool {
	if key == "" || !isIdentStart(key[0]) {
		return false
	}
	for i := 1; i < len(key); i++ {
		if !isIdentPart(key[i]) {
			return false
		}
	}
	return true
}

func parseValue(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	switch raw[0] {
	case '\'':
		end := strings.IndexByte(raw[1:], '\'')
		if end == -1 {
			return "", errors.New("unclosed single quote")
		}
		if err := validateQuoteTail(raw[1+end+1:]); err != nil {
			return "", err
		}
		return raw[1 : 1+end], nil
	case '"':
		var b strings.Builder
		escaped := false
		for i := 1; i < len(raw); i++ {
			ch := raw[i]
			if escaped {
				switch ch {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '"', '\\':
					b.WriteByte(ch)
				default:
					b.WriteByte('\\')
					b.WriteByte(ch)
				}
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				if err := validateQuoteTail(raw[i+1:]); err != nil {
					return "", err
				}
				return b.String(), nil
			}
			b.WriteByte(ch)
		}
		return "", errors.New("unclosed double quote")
	default:
		// Strip inline comments preceded by whitespace.
		for i := 0; i < len(raw); i++ {
			if raw[i] == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
				return strings.TrimSpace(raw[:i]), nil
			}
		}
		return strings.TrimSpace(raw), nil
	}
}
