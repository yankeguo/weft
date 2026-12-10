//go:build !linux

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/yankeguo/weft/internal/session"
)

// SupportsUIDIsolation reports whether Linux multi-UID OS isolation is supported
// on this platform (always false outside Linux).
func SupportsUIDIsolation() (bool, string) {
	return false, fmt.Sprintf("Linux multi-UID isolation is unavailable on %s", runtime.GOOS)
}

// HardenRoot is a no-op outside Linux.
func HardenRoot(string) error {
	return nil
}

// PrepareUser initializes the per-user workspace directory on non-Linux hosts.
// Because Linux multi-UID isolation is unavailable outside Linux, host HOME and
// TMPDIR are preserved (no synthetic home/ or tmp/ directories are created).
// Strict mode fails fast because Linux multi-UID isolation requires Linux.
func PrepareUser(rootDir string, uctx *session.UserContext, mode Mode) (*UserIsolation, error) {
	if mode == "" {
		mode = DefaultMode()
	}
	if mode != ModeAuto && mode != ModeStrict && mode != ModeOff {
		return nil, fmt.Errorf("invalid isolation mode %q (expected auto|strict|off)", mode)
	}
	if uctx == nil {
		return nil, errors.New("user context is required")
	}

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve root dir: %w", err)
	}

	if mode == ModeStrict {
		_, reason := SupportsUIDIsolation()
		return nil, fmt.Errorf("strict user isolation unavailable: %s (use --isolation auto or run in a Linux container)", reason)
	}

	if err := os.MkdirAll(uctx.WorkspaceDir, 0o700); err != nil {
		return nil, fmt.Errorf("create user dir %s: %w", uctx.WorkspaceDir, err)
	}

	notice := "UID isolation disabled (mode=off)"
	if mode != ModeOff {
		_, notice = SupportsUIDIsolation()
	}

	return &UserIsolation{
		Mode:    mode,
		User:    uctx.User,
		RootDir: absRoot,
		WorkDir: uctx.WorkspaceDir,
		Active:  false,
		Notice:  notice,
	}, nil
}
