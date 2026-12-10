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

const userEnvFileName = "env.json"

type userEnvFile struct {
	Vars map[string]string `json:"vars"`
}

var (
	userEnvLockMu sync.Mutex
	userEnvLocks  = make(map[string]*sync.Mutex)
)

func lockUserEnvDir(userDir string) func() {
	clean := filepath.Clean(userDir)
	userEnvLockMu.Lock()
	m, ok := userEnvLocks[clean]
	if !ok {
		m = &sync.Mutex{}
		userEnvLocks[clean] = m
	}
	userEnvLockMu.Unlock()
	m.Lock()
	return m.Unlock
}

// UserEnvPath returns the path to a user's private environment variable file
// (<rootDir>/data/users/<user>/env.json).
func UserEnvPath(userDir string) string {
	return filepath.Join(userDir, userEnvFileName)
}

// LoadUserEnv reads all per-user environment variables stored under <userDir>/env.json.
// Missing files return an empty non-nil map and nil error.
func LoadUserEnv(userDir string) (map[string]string, error) {
	if strings.TrimSpace(userDir) == "" {
		return map[string]string{}, nil
	}
	unlock := lockUserEnvDir(userDir)
	defer unlock()
	return loadUserEnvLocked(userDir)
}

func loadUserEnvLocked(userDir string) (map[string]string, error) {
	path := UserEnvPath(userDir)
	raw, err := os.ReadFile(path)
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
		if dotenv.ValidateUserEnvKey(k) == nil {
			out[k] = v
		}
	}
	return out, nil
}

// SetUserEnv validates key and atomically saves key=value into <userDir>/env.json (0600).
func SetUserEnv(userDir, key, value string) error {
	key = strings.TrimSpace(key)
	if err := dotenv.ValidateUserEnvKey(key); err != nil {
		return err
	}
	if value == "" {
		return fmt.Errorf("value for %s must not be empty (use /unset %s to remove it)", key, key)
	}
	if strings.TrimSpace(userDir) == "" {
		return errors.New("user directory is required")
	}

	unlock := lockUserEnvDir(userDir)
	defer unlock()

	vars, err := loadUserEnvLocked(userDir)
	if err != nil {
		return err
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
	if err := os.MkdirAll(userDir, 0o711); err != nil {
		return err
	}
	cp := make(map[string]string, len(vars))
	maps.Copy(cp, vars)
	raw, err := json.MarshalIndent(userEnvFile{Vars: cp}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	path := UserEnvPath(userDir)
	tmp, err := os.CreateTemp(userDir, ".env.json-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// ParseSetArgs parses the argument string passed to `/set` supporting both
// `/set KEY VALUE` (preserving spaces inside VALUE) and `/set KEY=VALUE`.
func ParseSetArgs(rest string) (key, value string, err error) {
	trimmed := strings.TrimSpace(rest)
	if trimmed == "" {
		return "", "", errors.New("usage: /set <KEY> <VALUE> (or /set <KEY>=<VALUE>)")
	}

	// Split at first ASCII whitespace (space or tab) or '=' if '=' precedes any whitespace.
	wsIdx := strings.IndexAny(trimmed, " \t")
	eqIdx := strings.IndexByte(trimmed, '=')
	if eqIdx > 0 && (wsIdx == -1 || eqIdx < wsIdx) {
		key = strings.TrimSpace(trimmed[:eqIdx])
		value = strings.TrimSpace(trimmed[eqIdx+1:])
	} else if wsIdx > 0 {
		key = strings.TrimSpace(trimmed[:wsIdx])
		value = strings.TrimSpace(trimmed[wsIdx+1:])
	} else {
		return "", "", fmt.Errorf("usage: /set %s <VALUE> (use /unset %s to remove)", trimmed, trimmed)
	}

	if err := dotenv.ValidateUserEnvKey(key); err != nil {
		return "", "", err
	}
	if value == "" {
		return "", "", fmt.Errorf("value for %s must not be empty (use /unset %s to remove)", key, key)
	}
	return key, value, nil
}

// MaskEnvValue produces a secret-safe display preview of a stored environment variable value.
func MaskEnvValue(val string) string {
	runes := []rune(val)
	if len(runes) <= 8 {
		return "****"
	}
	return string(runes[:4]) + "…" + string(runes[len(runes)-4:])
}
