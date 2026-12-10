package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultUser is the username assigned to local CLI/TUI sessions by default.
const DefaultUser = "cli"

// UserMeta represents optional per-user metadata stored in users/<user>/user.yaml.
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

// ResolveUserContext resolves per-user directories and the effective tool working directory.
// Rules:
// - user defaults to DefaultUser ("cli").
// - If explicitWorkDir is non-empty, use it.
// - Else if user == "cli", use cwd.
// - Else use and create <dataDir>/users/<user>/workspace/.
func ResolveUserContext(dataDir, user, explicitWorkDir, cwd string) (*UserContext, error) {
	if strings.TrimSpace(user) == "" {
		user = DefaultUser
	}
	if err := ValidateUser(user); err != nil {
		return nil, err
	}
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir: %w", err)
	}

	userDir := filepath.Join(absData, "users", user)
	workspaceDir := filepath.Join(userDir, "workspace")
	sessionsDir := filepath.Join(userDir, "sessions")

	var workDir string
	switch {
	case strings.TrimSpace(explicitWorkDir) != "":
		workDir, err = filepath.Abs(explicitWorkDir)
		if err != nil {
			return nil, fmt.Errorf("resolve workdir: %w", err)
		}
	case user == DefaultUser:
		if cwd == "" {
			cwd, err = os.Getwd()
			if err != nil {
				return nil, fmt.Errorf("get cwd: %w", err)
			}
		}
		workDir, err = filepath.Abs(cwd)
		if err != nil {
			return nil, fmt.Errorf("resolve cwd: %w", err)
		}
	default:
		if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
			return nil, fmt.Errorf("create user workspace %s: %w", workspaceDir, err)
		}
		workDir = workspaceDir
	}

	meta := UserMeta{User: user}
	if loaded, err := LoadUserMeta(userDir); err == nil {
		meta = loaded
		if meta.User == "" {
			meta.User = user
		}
	}

	return &UserContext{
		User:         user,
		UserDir:      userDir,
		WorkspaceDir: workspaceDir,
		SessionsDir:  sessionsDir,
		WorkDir:      workDir,
		Meta:         meta,
	}, nil
}

// LoadUserMeta reads optional users/<user>/user.yaml if present.
func LoadUserMeta(userDir string) (UserMeta, error) {
	var meta UserMeta
	path := filepath.Join(userDir, "user.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		return meta, err
	}
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		return meta, fmt.Errorf("parse %s: %w", path, err)
	}
	return meta, nil
}

// SaveUserMeta persists users/<user>/user.yaml.
func SaveUserMeta(userDir string, meta UserMeta) error {
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		return err
	}
	raw, err := yaml.Marshal(meta)
	if err != nil {
		return err
	}
	path := filepath.Join(userDir, "user.yaml")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("write %s: %w", path, err)
		}
		return err
	}
	return nil
}
