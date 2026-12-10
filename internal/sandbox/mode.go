package sandbox

import (
	"fmt"
	"os"
	"strings"
)

// Mode controls Linux multi-UID OS isolation behavior.
// Note that os.OpenRoot workspace confinement and bash environment scrubbing
// are always active for user sessions regardless of UID isolation mode.
type Mode string

const (
	// ModeAuto enables Linux multi-UID isolation automatically when running as
	// UID 0 on Linux (e.g., inside a Docker container), and falls back gracefully
	// to workspace-only confinement on macOS or non-root Linux.
	ModeAuto Mode = "auto"

	// ModeStrict requires Linux multi-UID OS isolation and fails fast if the
	// runtime cannot enforce per-user UID/GID separation.
	ModeStrict Mode = "strict"

	// ModeOff disables Linux multi-UID switching while keeping os.OpenRoot
	// filesystem confinement and bash environment scrubbing active.
	ModeOff Mode = "off"
)

// ParseMode parses an isolation mode string (empty defaults to ModeAuto).
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", string(ModeAuto):
		return ModeAuto, nil
	case string(ModeStrict), "uid":
		return ModeStrict, nil
	case string(ModeOff), "none", "workspace":
		return ModeOff, nil
	default:
		return "", fmt.Errorf("invalid isolation mode %q (expected auto|strict|off)", s)
	}
}

// DefaultMode returns the mode configured via WEFT_ISOLATION (or ModeAuto if unset/invalid).
func DefaultMode() Mode {
	m, err := ParseMode(os.Getenv("WEFT_ISOLATION"))
	if err != nil {
		return ModeAuto
	}
	return m
}

// Credential represents an allocated Linux UID/GID pair for a weft user.
type Credential struct {
	UID    uint32
	GID    uint32
	Active bool
}

// UserIsolation describes the active isolation environment for a user session.
type UserIsolation struct {
	Mode    Mode
	User    string
	RootDir string
	WorkDir string // <root>/data/users/<user>/workspace
	HomeDir string // <root>/data/users/<user>/home (only set when Active == true)
	TmpDir  string // <root>/data/users/<user>/tmp (only set when Active == true)
	Cred    Credential
	Active  bool   // true when Linux multi-UID OS isolation is enforced
	Notice  string // diagnostic note explaining why UID isolation is inactive
}

// Status summarizes the effective isolation state for diagnostics (`weft check`).
type Status struct {
	Mode      Mode
	UIDActive bool
	UID       uint32
	GID       uint32
	HasMapped bool
	Reason    string
	LookupErr string
}

// InspectStatus reports what isolation level will apply for (rootDir, user, mode)
// without modifying the filesystem or allocating new UIDs.
func InspectStatus(rootDir, user string, mode Mode) Status {
	if mode == "" {
		mode = DefaultMode()
	}
	st := Status{Mode: mode}
	if mode == ModeOff {
		st.Reason = "UID isolation disabled (workspace os.OpenRoot + clean bash env still active)"
		return st
	}
	supported, reason := SupportsUIDIsolation()
	if !supported {
		st.Reason = reason + " (workspace os.OpenRoot + clean bash env still active)"
		return st
	}
	st.UIDActive = true
	uid, ok, err := LookupUID(rootDir, user)
	if err != nil {
		st.LookupErr = err.Error()
		st.Reason = "uidmap error: " + err.Error()
	} else if ok {
		st.UID = uid
		st.GID = uid
		st.HasMapped = true
	}
	return st
}
