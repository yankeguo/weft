package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/yankeguo/weft/internal/dotenv"
)

const (
	userEnvFileName     = "env.json"
	userEnvLockFileName = ".env.lock"

	maxUserEnvFileBytes  = 1024 * 1024 // 1 MiB
	maxUserEnvValueBytes = 64 * 1024   // 64 KiB
	maxUserEnvKeys       = 256
)

type userEnvFile struct {
	Vars map[string]string `json:"vars"`
}

type refMutex struct {
	mu   sync.Mutex
	refs int
}

func lockRefMap(mapMu *sync.Mutex, mp *map[string]*refMutex, key string) func() {
	mapMu.Lock()
	if *mp == nil {
		*mp = make(map[string]*refMutex)
	}
	m := *mp
	entry, ok := m[key]
	if !ok {
		entry = &refMutex{}
		m[key] = entry
	}
	entry.refs++
	mapMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		mapMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(*mp, key)
		}
		mapMu.Unlock()
	}
}

var (
	userEnvLockMu sync.Mutex
	userEnvLocks  = make(map[string]*refMutex)
)

func canonicalDirKey(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return filepath.Clean(dir)
}

func lockUserEnvDir(userDir string) func() {
	return lockRefMap(&userEnvLockMu, &userEnvLocks, canonicalDirKey(userDir))
}

// UserEnvPath returns the path to a user's private environment variable file
// (<rootDir>/data/users/<user>/env.json).
func UserEnvPath(userDir string) string {
	return filepath.Join(userDir, userEnvFileName)
}

// LoadUserEnv reads all per-user environment variables stored under <userDir>/env.json.
// Missing files or directories return an empty non-nil map and nil error without creating files.
func LoadUserEnv(userDir string) (map[string]string, error) {
	if strings.TrimSpace(userDir) == "" {
		return map[string]string{}, nil
	}
	unlock := lockUserEnvDir(userDir)
	defer unlock()

	if _, err := os.Stat(userDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("stat %s: %w", userDir, err)
	}
	unlockFlock, err := lockFileSharedIfExists(filepath.Join(userDir, userEnvLockFileName))
	if err != nil {
		return nil, err
	}
	defer unlockFlock()

	return loadUserEnvLocked(userDir)
}

func loadUserEnvLocked(userDir string) (map[string]string, error) {
	path := UserEnvPath(userDir)
	raw, err := readConfinedRegularFile(userDir, userEnvFileName, maxUserEnvFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]string{}, nil
	}
	var file userEnvFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	out := make(map[string]string, len(file.Vars))
	for k, v := range file.Vars {
		if dotenv.ValidateUserEnvKey(k) == nil && v != "" && !strings.ContainsRune(v, 0) {
			out[k] = v
		}
	}
	return out, nil
}

// SetUserEnv validates key and value and atomically saves key=value into <userDir>/env.json (0600).
func SetUserEnv(userDir, key, value string) error {
	key = strings.TrimSpace(key)
	if err := dotenv.ValidateUserEnvKey(key); err != nil {
		return err
	}
	if value == "" {
		return fmt.Errorf("value for %s must not be empty (unset %s to remove it)", key, key)
	}
	if strings.ContainsRune(value, 0) {
		return fmt.Errorf("value for %s must not contain NUL bytes", key)
	}
	if len(value) > maxUserEnvValueBytes {
		return fmt.Errorf("value for %s exceeds maximum size of %d bytes", key, maxUserEnvValueBytes)
	}
	if strings.TrimSpace(userDir) == "" {
		return errors.New("user directory is required")
	}

	unlock := lockUserEnvDir(userDir)
	defer unlock()

	if err := os.MkdirAll(userDir, 0o700); err != nil {
		return err
	}
	unlockFlock, err := lockFileExclusive(filepath.Join(userDir, userEnvLockFileName))
	if err != nil {
		return err
	}
	defer unlockFlock()

	vars, err := loadUserEnvLocked(userDir)
	if err != nil {
		return err
	}
	if _, exists := vars[key]; !exists && len(vars) >= maxUserEnvKeys {
		return fmt.Errorf("user environment variable limit (%d) exceeded", maxUserEnvKeys)
	}
	vars[key] = value
	return saveUserEnvLocked(userDir, vars)
}

// UnsetUserEnv removes key from <userDir>/env.json atomically and reports whether it existed.
func UnsetUserEnv(userDir, key string) (bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return false, errors.New("environment variable name is required")
	}
	if strings.TrimSpace(userDir) == "" {
		return false, errors.New("user directory is required")
	}

	unlock := lockUserEnvDir(userDir)
	defer unlock()

	if _, err := os.Stat(userDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("stat %s: %w", userDir, err)
	}
	unlockFlock, err := lockFileExclusive(filepath.Join(userDir, userEnvLockFileName))
	if err != nil {
		return false, err
	}
	defer unlockFlock()

	vars, err := loadUserEnvLocked(userDir)
	if err != nil {
		return false, err
	}
	if _, ok := vars[key]; !ok {
		return false, nil
	}
	delete(vars, key)
	if err := saveUserEnvLocked(userDir, vars); err != nil {
		return false, err
	}
	return true, nil
}

func saveUserEnvLocked(userDir string, vars map[string]string) error {
	cp := make(map[string]string, len(vars))
	maps.Copy(cp, vars)
	raw, err := json.MarshalIndent(userEnvFile{Vars: cp}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	path := UserEnvPath(userDir)
	if err := writeConfinedAtomic(userDir, userEnvFileName, ".env.json-", raw, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// ParseSetArgs parses the argument string passed to `set` / `/set` supporting both
// `KEY VALUE` (preserving internal spaces/newlines) and `KEY=VALUE`.
// Raw input is never echoed in error messages so mistyped secrets are never leaked.
func ParseSetArgs(rest string) (key, value string, err error) {
	const usageErr = "usage: set <KEY> <VALUE> or <KEY>=<VALUE>"
	trimmed := strings.TrimSpace(rest)
	if trimmed == "" {
		return "", "", errors.New(usageErr)
	}

	// Split at first ASCII whitespace (space, tab, CR, LF) or '=' if '=' precedes whitespace.
	wsIdx := strings.IndexAny(trimmed, " \t\r\n")
	eqIdx := strings.IndexByte(trimmed, '=')
	if eqIdx > 0 && (wsIdx == -1 || eqIdx < wsIdx) {
		key = strings.TrimSpace(trimmed[:eqIdx])
		value = strings.TrimSpace(trimmed[eqIdx+1:])
	} else if wsIdx > 0 {
		key = strings.TrimSpace(trimmed[:wsIdx])
		value = strings.TrimSpace(trimmed[wsIdx+1:])
	} else {
		return "", "", errors.New(usageErr)
	}

	if err := dotenv.ValidateUserEnvKey(key); err != nil {
		// Never echo raw key input because a user may have mistyped a secret
		// in the key position (e.g. `sk-secret123=val` or `KEY:secret=val`).
		if dotenv.IsReservedOrBlockedEnvKey(key) {
			return "", "", errors.New("environment variable name is reserved or blocked by weft sandbox policy")
		}
		return "", "", errors.New("invalid environment variable name: must match [A-Za-z_][A-Za-z0-9_]* (<= 128 chars); " + usageErr)
	}
	if value == "" {
		return "", "", fmt.Errorf("value for %s must not be empty (unset %s to remove)", key, key)
	}
	if strings.ContainsRune(value, 0) {
		return "", "", fmt.Errorf("value for %s must not contain NUL bytes", key)
	}
	if len(value) > maxUserEnvValueBytes {
		return "", "", fmt.Errorf("value for %s exceeds maximum size of %d bytes", key, maxUserEnvValueBytes)
	}
	return key, value, nil
}

// MaskEnvValue produces a secret-safe, rune-aware display preview of a stored value:
//   - <= 8 runes:  "****"
//   - 9..15 runes: first 2 + "…" + last 2
//   - >= 16 runes: first 4 + "…" + last 4
func MaskEnvValue(val string) string {
	runes := []rune(val)
	switch {
	case len(runes) <= 8:
		return "****"
	case len(runes) < 16:
		return string(runes[:2]) + "…" + string(runes[len(runes)-2:])
	default:
		return string(runes[:4]) + "…" + string(runes[len(runes)-4:])
	}
}
