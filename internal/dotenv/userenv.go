package dotenv

import (
	"fmt"
	"strings"
)

// ReservedSandboxEnvKeys are always managed by weft's sandbox and may never be
// overridden through WEFT_BASH_ENV_PASS or per-user /set variables.
var ReservedSandboxEnvKeys = map[string]bool{
	"PATH":            true,
	"HOME":            true,
	"PWD":             true,
	"SHELL":           true,
	"USER":            true,
	"LOGNAME":         true,
	"TMPDIR":          true,
	"TEMP":            true,
	"TMP":             true,
	"XDG_CACHE_HOME":  true,
	"XDG_CONFIG_HOME": true,
	"XDG_DATA_HOME":   true,
	"XDG_RUNTIME_DIR": true,
	"XDG_STATE_HOME":  true,
}

// BlockedDangerousEnvKeys are dynamic-linker, shell-startup, or interpreter-injection
// variables that may never be set via WEFT_BASH_ENV_PASS or per-user /set variables.
var BlockedDangerousEnvKeys = map[string]bool{
	"LD_PRELOAD":            true,
	"LD_LIBRARY_PATH":       true,
	"LD_AUDIT":              true,
	"LD_DEBUG":              true,
	"DYLD_INSERT_LIBRARIES": true,
	"DYLD_LIBRARY_PATH":     true,
	"DYLD_FRAMEWORK_PATH":   true,
	"ENV":                   true,
	"BASH_ENV":              true,
	"IFS":                   true,
	"CDPATH":                true,
	"GCONV_PATH":            true,
	"SHELLOPTS":             true,
	"BASHOPTS":              true,
	"PS4":                   true,
	"PROMPT_COMMAND":        true,
	"ZDOTDIR":               true,
	"PYTHONSTARTUP":         true,
	"NODE_OPTIONS":          true,
	"PERL5OPT":              true,
	"RUBYOPT":               true,
	"JAVA_TOOL_OPTIONS":     true,
	"_JAVA_OPTIONS":         true,
	"JDK_JAVA_OPTIONS":      true,
	"GLIBC_TUNABLES":        true,
	"HOSTALIASES":           true,
	"LOCPATH":               true,
	"NLSPATH":               true,
}

// IsReservedOrBlockedEnvKey reports whether key is reserved by the sandbox,
// blocked for security, or in the WEFT_* control namespace.
func IsReservedOrBlockedEnvKey(key string) bool {
	if key == "" {
		return true
	}
	if ReservedSandboxEnvKeys[key] || BlockedDangerousEnvKeys[key] || strings.HasPrefix(key, "WEFT_") {
		return true
	}
	// Also block any LD_*, DYLD_* dynamic loader variables and exported bash functions.
	if strings.HasPrefix(key, "LD_") || strings.HasPrefix(key, "DYLD_") || strings.HasPrefix(key, "BASH_FUNC_") {
		return true
	}
	return false
}

// ValidateUserEnvKey verifies that key is a safe POSIX environment variable name
// suitable for per-user credentials and /set commands.
func ValidateUserEnvKey(key string) error {
	if key == "" {
		return fmt.Errorf("environment variable name must not be empty")
	}
	if len(key) > 128 {
		return fmt.Errorf("environment variable name %q exceeds 128 characters", key)
	}
	if !isIdentStart(key[0]) {
		return fmt.Errorf("invalid environment variable name %q: must start with [A-Za-z_]", key)
	}
	for i := 1; i < len(key); i++ {
		if !isIdentPart(key[i]) {
			return fmt.Errorf("invalid environment variable name %q: only [A-Za-z0-9_] characters are allowed", key)
		}
	}
	if IsReservedOrBlockedEnvKey(key) {
		return fmt.Errorf("environment variable name %q is reserved or blocked by weft sandbox policy", key)
	}
	return nil
}

// ExpandUserTemplate expands both ${VAR} (including ${VAR:-default} / ${VAR-default})
// and bare $VAR placeholders against userEnv (for declared keys only, highest precedence)
// with fallback to sysLookup (OS env > ./.env).
//
// userEnv is consulted ONLY when declared[name] is true (and non-empty), preventing
// per-user variables from hijacking undeclared system placeholders or leaking across
// servers. Bare $VAR expansion is likewise restricted to names present in declared so
// unrelated literals containing '$' (such as passwords or prices) are preserved.
// Escaped "$$" becomes a single literal "$". Missing variables without defaults
// are returned in missing (deduplicated in encounter order) and expand to "".
func ExpandUserTemplate(
	input string,
	userEnv map[string]string,
	declared map[string]bool,
	sysLookup func(string) (string, bool),
) (string, []string) {
	if !strings.ContainsRune(input, '$') {
		return input, nil
	}
	lookup := func(name string) (string, bool) {
		if declared[name] && userEnv != nil {
			if v, ok := userEnv[name]; ok && v != "" {
				return v, true
			}
		}
		if sysLookup != nil {
			return sysLookup(name)
		}
		return "", false
	}

	var out strings.Builder
	out.Grow(len(input))

	var missing []string
	seenMissing := make(map[string]struct{})
	addMissing := func(name string) {
		if name == "" {
			return
		}
		if _, dup := seenMissing[name]; !dup {
			seenMissing[name] = struct{}{}
			missing = append(missing, name)
		}
	}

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
				addMissing(missName)
				out.WriteString(val)
				i += 2 + end + 1
				continue
			}
		}
		if i+1 < len(input) && isIdentStart(input[i+1]) {
			j := i + 2
			for j < len(input) && isIdentPart(input[j]) {
				j++
			}
			name := input[i+1 : j]
			if declared[name] {
				if val, ok := lookup(name); ok {
					out.WriteString(val)
				} else {
					addMissing(name)
				}
				i = j
				continue
			}
			out.WriteString(input[i:j])
			i = j
			continue
		}
		out.WriteByte(input[i])
		i++
	}
	return out.String(), missing
}

// ReferencesVar reports whether input contains a ${varName} (with optional default)
// or bare $varName placeholder (not escaped via $$).
func ReferencesVar(input, varName string) bool {
	if varName == "" || !strings.ContainsRune(input, '$') {
		return false
	}
	for i := 0; i < len(input); {
		if input[i] != '$' {
			i++
			continue
		}
		if i+1 < len(input) && input[i+1] == '$' {
			i += 2
			continue
		}
		if i+1 < len(input) && input[i+1] == '{' {
			end := strings.IndexByte(input[i+2:], '}')
			if end != -1 {
				expr := input[i+2 : i+2+end]
				name := expr
				if idx := strings.IndexByte(expr, '-'); idx >= 0 {
					if idx > 0 && expr[idx-1] == ':' {
						name = expr[:idx-1]
					} else {
						name = expr[:idx]
					}
				}
				if strings.TrimSpace(name) == varName {
					return true
				}
				i += 2 + end + 1
				continue
			}
		}
		if i+1 < len(input) && isIdentStart(input[i+1]) {
			j := i + 2
			for j < len(input) && isIdentPart(input[j]) {
				j++
			}
			if input[i+1:j] == varName {
				return true
			}
			i = j
			continue
		}
		i++
	}
	return false
}

func isIdentStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}
