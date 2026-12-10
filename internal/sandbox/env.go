package sandbox

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yankeguo/weft/internal/dotenv"
)

// EnvBashPass is the WEFT_* configuration environment variable listing
// comma-separated variable names or glob patterns (e.g. "GITHUB_TOKEN,JIRA_*")
// allowed to be passed into user-level sandboxed bash command executions.
const EnvBashPass = "WEFT_BASH_ENV_PASS"

// defaultBashEnvPass lists non-secret runtime environment variables safe to
// inherit into sandboxed bash subprocesses. API keys, tokens, .env values, and
// WEFT_* control variables are intentionally never inherited unless explicitly
// allowlisted via WEFT_BASH_ENV_PASS.
var defaultBashEnvPass = []string{
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"TERM",
	"TZ",
	"NO_COLOR",
	"COLORTERM",
	"HTTP_PROXY",
	"HTTPS_PROXY",
	"NO_PROXY",
	"http_proxy",
	"https_proxy",
	"no_proxy",
	"SSL_CERT_FILE",
	"SSL_CERT_DIR",
	"GOPATH",
	"GOROOT",
	"VIRTUAL_ENV",
	"NODE_PATH",
	"PYTHONPATH",
}

// ValidateBashEnvPass checks WEFT_BASH_ENV_PASS (OS env > <rootDir>/.env) for
// malformed glob patterns or overly broad catch-all wildcards ("*").
func ValidateBashEnvPass(rootDir string) (spec string, invalidPatterns []string, hasCatchAll bool) {
	var dotEnv map[string]string
	if strings.TrimSpace(rootDir) != "" {
		if loaded, err := dotenv.LoadFile(filepath.Join(rootDir, ".env")); err == nil {
			dotEnv = loaded
		}
	}
	if v, ok := os.LookupEnv(EnvBashPass); ok {
		spec = strings.TrimSpace(v)
	} else if dotEnv != nil {
		spec = strings.TrimSpace(dotEnv[EnvBashPass])
	}
	if spec == "" {
		return "", nil, false
	}
	for _, item := range strings.Split(spec, ",") {
		pat := strings.TrimSpace(item)
		if pat == "" {
			continue
		}
		if pat == "*" {
			hasCatchAll = true
		}
		if _, err := path.Match(pat, ""); err != nil {
			invalidPatterns = append(invalidPatterns, pat)
		}
	}
	return spec, invalidPatterns, hasCatchAll
}

const defaultSafePath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// ResolveBashEnvPass evaluates WEFT_BASH_ENV_PASS (OS env taking precedence over
// <rootDir>/.env) and returns the raw allowlist spec, sorted matched variable
// names, and their resolved values (OS env taking precedence over .env).
//
// Each comma-separated entry supports exact names (e.g. "GITHUB_TOKEN") or
// shell-style glob patterns (e.g. "JIRA_*", "MY_SVC_*"). Reserved sandbox keys
// and WEFT_* control variables are never passed through.
func ResolveBashEnvPass(rootDir string) (spec string, keys []string, values map[string]string) {
	var dotEnv map[string]string
	if strings.TrimSpace(rootDir) != "" {
		if loaded, err := dotenv.LoadFile(filepath.Join(rootDir, ".env")); err == nil {
			dotEnv = loaded
		}
	}

	if v, ok := os.LookupEnv(EnvBashPass); ok {
		spec = strings.TrimSpace(v)
	} else if dotEnv != nil {
		spec = strings.TrimSpace(dotEnv[EnvBashPass])
	}
	if spec == "" {
		return "", nil, nil
	}

	var patterns []string
	for _, item := range strings.Split(spec, ",") {
		if pat := strings.TrimSpace(item); pat != "" {
			patterns = append(patterns, pat)
		}
	}
	if len(patterns) == 0 {
		return "", nil, nil
	}

	// Build candidate pool with OS environment taking precedence over .env.
	candidates := make(map[string]string, len(dotEnv)+16)
	for k, v := range dotEnv {
		if isPassableCandidate(k) {
			candidates[k] = v
		}
	}
	for _, entry := range os.Environ() {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || !isPassableCandidate(k) {
			continue
		}
		candidates[k] = v
	}

	values = make(map[string]string)
	for k, v := range candidates {
		if matchesAnyPattern(patterns, k) {
			values[k] = v
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return spec, keys, values
}

func isPassableCandidate(key string) bool {
	return !dotenv.IsReservedOrBlockedEnvKey(key)
}

func matchesAnyPattern(patterns []string, key string) bool {
	for _, pat := range patterns {
		if pat == key {
			return true
		}
		if matched, err := path.Match(pat, key); err == nil && matched {
			return true
		}
	}
	return false
}

func buildBaseSandboxEnv(iso *UserIsolation, workDir string) ([]string, map[string]bool) {
	pathVal := os.Getenv("PATH")
	if strings.TrimSpace(pathVal) == "" {
		pathVal = defaultSafePath
	}

	uidActive := iso != nil && iso.Active

	seen := make(map[string]bool, len(dotenv.ReservedSandboxEnvKeys)+len(defaultBashEnvPass))
	for k := range dotenv.ReservedSandboxEnvKeys {
		seen[k] = true
	}

	env := []string{
		"PATH=" + pathVal,
	}
	if workDir != "" {
		env = append(env, "PWD="+workDir)
	}

	if uidActive {
		homeDir := workDir
		if iso.HomeDir != "" {
			homeDir = iso.HomeDir
		}
		userName := "weft"
		if iso.User != "" {
			userName = iso.User
		}
		env = append(env,
			"HOME="+homeDir,
			"SHELL=/bin/sh",
			"USER="+userName,
			"LOGNAME="+userName,
		)
		if iso.TmpDir != "" {
			env = append(env,
				"TMPDIR="+iso.TmpDir,
				"TEMP="+iso.TmpDir,
				"TMP="+iso.TmpDir,
			)
		}
		if homeDir != "" {
			env = append(env,
				"XDG_CACHE_HOME="+homeDir+"/.cache",
				"XDG_CONFIG_HOME="+homeDir+"/.config",
				"XDG_DATA_HOME="+homeDir+"/.local/share",
				"XDG_STATE_HOME="+homeDir+"/.local/state",
			)
		}
	} else {
		for _, key := range []string{
			"HOME",
			"SHELL",
			"USER",
			"LOGNAME",
			"TMPDIR",
			"TEMP",
			"TMP",
			"XDG_CACHE_HOME",
			"XDG_CONFIG_HOME",
			"XDG_DATA_HOME",
			"XDG_RUNTIME_DIR",
			"XDG_STATE_HOME",
		} {
			if val, ok := os.LookupEnv(key); ok && !strings.ContainsRune(val, 0) {
				env = append(env, key+"="+val)
			}
		}
	}

	for _, key := range defaultBashEnvPass {
		if seen[key] {
			continue
		}
		if val, ok := os.LookupEnv(key); ok && !strings.ContainsRune(val, 0) {
			if uidActive && (key == "GOPATH" || key == "PYTHONPATH" || key == "VIRTUAL_ENV" || key == "NODE_PATH") {
				if val == "/root" || strings.HasPrefix(val, "/root/") {
					seen[key] = true
					continue
				}
			}
			env = append(env, key+"="+val)
			seen[key] = true
		}
	}

	return env, seen
}

// BuildBashEnv builds a clean, allowlist-based environment for a sandboxed bash
// subprocess so host/container secrets (such as LLM *_API_KEY or WEFT_*) are
// never leaked by default into child processes.
//
// When Linux multi-UID isolation is active (iso.Active == true), HOME, TMPDIR,
// XDG_* and USER/LOGNAME are rewritten to the user's isolated directories.
// When UID isolation is inactive (e.g. macOS, non-root Linux, or --isolation off),
// the host process's HOME, TMPDIR, XDG_*, USER/LOGNAME and SHELL are preserved
// so local developer toolchains and caches work naturally.
//
// Operators who need specific service credentials exposed to skill scripts or
// user commands can list variable names or glob patterns in WEFT_BASH_ENV_PASS
// (e.g. "GITHUB_TOKEN,JIRA_*"), sourced from OS env with fallback to <root>/.env.
func BuildBashEnv(iso *UserIsolation, workDir string) []string {
	rootDir := ""
	if iso != nil {
		rootDir = iso.RootDir
	}

	env, baseProtected := buildBaseSandboxEnv(iso, workDir)

	passSeen := make(map[string]bool, len(baseProtected))
	for k := range baseProtected {
		passSeen[k] = true
	}

	_, extraKeys, extraVals := ResolveBashEnvPass(rootDir)
	for _, key := range extraKeys {
		if passSeen[key] {
			continue
		}
		val := extraVals[key]
		if strings.ContainsRune(val, 0) {
			continue
		}
		env = append(env, key+"="+val)
		passSeen[key] = true
	}

	// Append per-user environment variables (from ./data/users/<user>/env.json),
	// overriding WEFT_BASH_ENV_PASS entries while enforcing the sandbox blocklist
	// and protecting reserved / host defaultBashEnvPass keys.
	if iso != nil && len(iso.UserEnv) > 0 {
		userKeys := make([]string, 0, len(iso.UserEnv))
		for k := range iso.UserEnv {
			if dotenv.ValidateUserEnvKey(k) == nil && !baseProtected[k] {
				userKeys = append(userKeys, k)
			}
		}
		slices.Sort(userKeys)
		for _, key := range userKeys {
			val := iso.UserEnv[key]
			if val == "" || strings.ContainsRune(val, 0) {
				continue
			}
			prefix := key + "="
			replaced := false
			for i, entry := range env {
				if strings.HasPrefix(entry, prefix) {
					env[i] = prefix + val
					replaced = true
					break
				}
			}
			if !replaced {
				env = append(env, prefix+val)
			}
		}
	}

	return env
}

// BuildMCPEnv builds a clean sandboxed environment for a stdio MCP subprocess:
// it includes the safe sandbox base environment plus only the explicit extra
// variables configured for that MCP server, without inheriting WEFT_BASH_ENV_PASS
// or unscoped per-user iso.UserEnv variables.
func BuildMCPEnv(iso *UserIsolation, extra map[string]string) []string {
	workDir := ""
	if iso != nil {
		workDir = iso.WorkDir
	}
	return buildMCPEnvForWorkDir(iso, workDir, extra)
}

func buildMCPEnvForWorkDir(iso *UserIsolation, workDir string, extra map[string]string) []string {
	env, _ := buildBaseSandboxEnv(iso, workDir)
	if len(extra) == 0 {
		return env
	}

	keys := make([]string, 0, len(extra))
	for k := range extra {
		if k == "" || strings.ContainsRune(k, 0) || strings.ContainsRune(k, '=') {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, key := range keys {
		val := extra[key]
		if strings.ContainsRune(val, 0) {
			continue
		}
		prefix := key + "="
		replaced := false
		for i, entry := range env {
			if strings.HasPrefix(entry, prefix) {
				env[i] = prefix + val
				replaced = true
				break
			}
		}
		if !replaced {
			env = append(env, prefix+val)
		}
	}
	return env
}

// WrapShellCommand prefixes a sandboxed shell command with a restrictive umask
// when Linux multi-UID isolation is active so newly created files (including
// any written to shared /tmp) stay private to the executing user.
func WrapShellCommand(command string, iso *UserIsolation) string {
	if iso == nil || !iso.Active {
		return command
	}
	return "umask 0077\n" + command
}
