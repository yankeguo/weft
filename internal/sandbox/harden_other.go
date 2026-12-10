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

// PrepareUser initializes per-user workspace/home/tmp directories on non-Linux hosts.
// Strict mode fails fast because Linux multi-UID isolation requires Linux.
func PrepareUser(rootDir string, uctx *session.UserContext, mode Mode) (*UserIsolation, error) {
	if mode == "" {
		mode = DefaultMode()
	}
	if uctx == nil {
		return nil, errors.New("user context is required")
	}

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve root dir: %w", err)
	}

	homeDir := filepath.Join(uctx.UserDir, "home")
	tmpDir := filepath.Join(uctx.UserDir, "tmp")

	for _, d := range []string{uctx.WorkspaceDir, homeDir, tmpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create user dir %s: %w", d, err)
		}
	}

	if mode == ModeStrict {
		_, reason := SupportsUIDIsolation()
		return nil, fmt.Errorf("strict user isolation unavailable: %s (use --isolation auto or run in a Linux container)", reason)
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
		HomeDir: homeDir,
		TmpDir:  tmpDir,
		Active:  false,
		Notice:  notice,
	}, nil
}
