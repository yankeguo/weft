package sandbox

import (
	"os"
	"strings"
)

// defaultBashEnvPass lists non-secret runtime environment variables safe to
// inherit into sandboxed bash subprocesses. API keys, tokens, .env values, and
// WEFT_* control variables are intentionally never inherited.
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

const defaultSafePath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// BuildBashEnv builds a clean, allowlist-based environment for a sandboxed bash
// subprocess so host/container secrets (such as *_API_KEY or WEFT_*) are never
// leaked into child processes.
//
// Operators who explicitly need additional variables exposed to bash may list
// their names in WEFT_BASH_ENV_PASS (comma-separated).
func BuildBashEnv(iso *UserIsolation, workDir string) []string {
	pathVal := os.Getenv("PATH")
	if strings.TrimSpace(pathVal) == "" {
		pathVal = defaultSafePath
	}

	homeDir := workDir
	tmpDir := ""
	userName := "weft"
	if iso != nil {
		if iso.HomeDir != "" {
			homeDir = iso.HomeDir
		}
		tmpDir = iso.TmpDir
		if iso.User != "" {
			userName = iso.User
		}
	}

	seen := map[string]bool{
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
	}

	env := []string{
		"PATH=" + pathVal,
		"HOME=" + homeDir,
		"PWD=" + workDir,
		"SHELL=/bin/sh",
		"USER=" + userName,
		"LOGNAME=" + userName,
	}
	if tmpDir != "" {
		env = append(env,
			"TMPDIR="+tmpDir,
			"TEMP="+tmpDir,
			"TMP="+tmpDir,
		)
	}
	if homeDir != "" {
		env = append(env,
			"XDG_CACHE_HOME="+homeDir+"/.cache",
			"XDG_CONFIG_HOME="+homeDir+"/.config",
			"XDG_DATA_HOME="+homeDir+"/.local/share",
		)
	}

	for _, key := range defaultBashEnvPass {
		if seen[key] {
			continue
		}
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
			seen[key] = true
		}
	}

	if extra := strings.TrimSpace(os.Getenv("WEFT_BASH_ENV_PASS")); extra != "" {
		for _, item := range strings.Split(extra, ",") {
			key := strings.TrimSpace(item)
			if key == "" || seen[key] {
				continue
			}
			if val, ok := os.LookupEnv(key); ok {
				env = append(env, key+"="+val)
				seen[key] = true
			}
		}
	}

	return env
}

// WrapShellCommand prefixes a sandboxed shell command with a restrictive umask
// so newly created files (including any written to shared /tmp) stay private to
// the executing user.
func WrapShellCommand(command string, iso *UserIsolation) string {
	if iso == nil {
		return command
	}
	return "umask 0077\n" + command
}
