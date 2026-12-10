package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.yaml.in/yaml/v4"
)

const (
	userMetaFileName     = "user.yaml"
	userMetaLockFileName = ".user.lock"
	maxUserMetaFileBytes = 1024 * 1024 // 1 MiB
)

var (
	userMetaLockMu sync.Mutex
	userMetaLocks  = make(map[string]*refMutex)
)

// DefaultUser is the username assigned to local CLI/TUI sessions by default.
const DefaultUser = "cli"

// UserMeta represents optional per-user metadata stored in data/users/<user>/user.yaml.
type UserMeta struct {
	User         string `yaml:"user,omitempty"`
	Channel      string `yaml:"channel,omitempty"`
	ExternalID   string `yaml:"external_id,omitempty"`
	DisplayName  string `yaml:"display_name,omitempty"`
	DefaultModel string `yaml:"default_model,omitempty"`
	DefaultAgent string `yaml:"default_agent,omitempty"`
}

// UserContext holds the resolved runtime directories for a specific user principal.
type UserContext struct {
	User         string
	UserDir      string
	WorkspaceDir string
	SessionsDir  string
	WorkDir      string
	Meta         UserMeta
}

// ValidateUser ensures a user identifier is safe to use as a single directory component.
func ValidateUser(user string) error {
	return validateDirKey("user", user)
}

// ValidateSessionID ensures a session ID is safe to use as a single directory component.
func ValidateSessionID(id string) error {
	return validateDirKey("session id", id)
}

// SanitizeUserKey deterministically converts arbitrary channel/scope/external ID
// segments into a valid ValidateUser-compliant directory key (<= 128 chars, [a-zA-Z0-9._-]).
// Whenever normalization or truncation occurs, a short SHA-256 suffix is appended
// to guarantee collision resistance across distinct external identities.
func SanitizeUserKey(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	if len(nonEmpty) == 0 {
		return DefaultUser
	}
	raw := strings.Join(nonEmpty, "_")
	var sb strings.Builder
	sb.Grow(len(raw))
	changed := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.'
		if ok {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('_')
			changed = true
		}
	}
	s := sb.String()
	for strings.HasPrefix(s, ".") {
		s = "u_" + strings.TrimLeft(s, ".")
		changed = true
	}
	if strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", "_")
		changed = true
	}
	if s == "" {
		s = "u"
		changed = true
	}

	const maxKeyLen = 128
	ambiguous := false
	if len(nonEmpty) > 1 {
		for i := 0; i < len(nonEmpty)-1; i++ {
			if strings.ContainsRune(nonEmpty[i], '_') {
				ambiguous = true
				break
			}
		}
		if !ambiguous && len(nonEmpty) == 2 && strings.HasPrefix(nonEmpty[1], "chat_") {
			ambiguous = true
		}
		if !ambiguous && endsWithHexSuffix(s) {
			ambiguous = true
		}
	}
	if !changed && !ambiguous && len(s) <= maxKeyLen && ValidateUser(s) == nil {
		return s
	}

	sum := sha256.Sum256([]byte(strings.Join(nonEmpty, "\x00")))
	suffix := "_" + hex.EncodeToString(sum[:6]) // 13 chars
	prefixLimit := maxKeyLen - len(suffix)
	if len(s) > prefixLimit {
		s = strings.TrimRight(s[:prefixLimit], "._-")
		if s == "" {
			s = "u"
		}
	}
	candidate := s + suffix
	if ValidateUser(candidate) != nil {
		return "u" + suffix
	}
	return candidate
}

func endsWithHexSuffix(s string) bool {
	if len(s) < 13 || s[len(s)-13] != '_' {
		return false
	}
	for i := len(s) - 12; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func validateDirKey(label, key string) error {
	if key == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	if len(key) > 128 {
		return fmt.Errorf("%s exceeds 128 characters", label)
	}
	if key[0] == '.' || strings.Contains(key, "..") {
		return fmt.Errorf("invalid %s %q: must not start with '.' or contain '..'", label, key)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		valid := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !valid {
			return fmt.Errorf("invalid %s %q: only [a-zA-Z0-9._-] characters are allowed", label, key)
		}
	}
	return nil
}

// UsersRoot returns the users directory under a weft root (<rootDir>/data/users).
func UsersRoot(rootDir string) string {
	return filepath.Join(rootDir, "data", "users")
}

// ResolveUserContext resolves per-user directories under <rootDir>/data/users/<user>/
// and ensures <rootDir>/data/users/<user>/workspace/ exists for every user (including cli).
func ResolveUserContext(rootDir, user string) (*UserContext, error) {
	if strings.TrimSpace(user) == "" {
		user = DefaultUser
	}
	if err := ValidateUser(user); err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve root dir: %w", err)
	}

	userDir := filepath.Join(UsersRoot(absRoot), user)
	workspaceDir := filepath.Join(userDir, "workspace")
	sessionsDir := filepath.Join(userDir, "sessions")

	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		return nil, fmt.Errorf("create user workspace %s: %w", workspaceDir, err)
	}

	meta := UserMeta{User: user}
	loaded, err := LoadUserMeta(userDir)
	if err == nil {
		meta = loaded
		if meta.User == "" {
			meta.User = user
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	return &UserContext{
		User:         user,
		UserDir:      userDir,
		WorkspaceDir: workspaceDir,
		SessionsDir:  sessionsDir,
		WorkDir:      workspaceDir,
		Meta:         meta,
	}, nil
}

// LookupUserContext resolves per-user directories under <rootDir>/data/users/<user>/
// WITHOUT creating any directories on disk. Returns (ctx, false, nil) when the user's
// workspace directory does not exist.
func LookupUserContext(rootDir, user string) (UserContext, bool, error) {
	if strings.TrimSpace(user) == "" {
		user = DefaultUser
	}
	if err := ValidateUser(user); err != nil {
		return UserContext{}, false, err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return UserContext{}, false, fmt.Errorf("resolve root dir: %w", err)
	}

	userDir := filepath.Join(UsersRoot(absRoot), user)
	workspaceDir := filepath.Join(userDir, "workspace")
	sessionsDir := filepath.Join(userDir, "sessions")

	info, err := os.Stat(workspaceDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return UserContext{}, false, nil
		}
		return UserContext{}, false, err
	}
	if !info.IsDir() {
		return UserContext{}, false, nil
	}

	meta := UserMeta{User: user}
	loaded, err := LoadUserMeta(userDir)
	if err == nil {
		meta = loaded
		if meta.User == "" {
			meta.User = user
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return UserContext{}, false, err
	}

	return UserContext{
		User:         user,
		UserDir:      userDir,
		WorkspaceDir: workspaceDir,
		SessionsDir:  sessionsDir,
		WorkDir:      workspaceDir,
		Meta:         meta,
	}, true, nil
}

// LoadUserMeta reads optional data/users/<user>/user.yaml confined to userDir.
func LoadUserMeta(userDir string) (UserMeta, error) {
	var meta UserMeta
	path := filepath.Join(userDir, userMetaFileName)
	raw, err := readConfinedRegularFile(userDir, userMetaFileName, maxUserMetaFileBytes)
	if err != nil {
		return meta, err
	}
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		return meta, fmt.Errorf("parse %s: %w", path, err)
	}
	return meta, nil
}

// SaveUserMeta atomically persists data/users/<user>/user.yaml with 0600 permissions.
func SaveUserMeta(userDir string, meta UserMeta) error {
	if strings.TrimSpace(userDir) == "" {
		return errors.New("user directory is required")
	}
	unlock := lockRefMap(&userMetaLockMu, &userMetaLocks, canonicalDirKey(userDir))
	defer unlock()

	if err := os.MkdirAll(userDir, 0o700); err != nil {
		return err
	}
	unlockFlock, err := lockFileExclusive(filepath.Join(userDir, userMetaLockFileName))
	if err != nil {
		return err
	}
	defer unlockFlock()

	raw, err := yaml.Marshal(meta)
	if err != nil {
		return err
	}
	path := filepath.Join(userDir, userMetaFileName)
	if err := writeConfinedAtomic(userDir, userMetaFileName, ".user.yaml-", raw, 0o600); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("write %s: %w", path, err)
		}
		return err
	}
	return nil
}
