//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/yankeguo/weft/internal/session"
)

var hardenMu sync.Mutex

// Required Linux capability bits for multi-UID OS isolation.
const (
	capChown  uint64 = 1 << 0
	capFowner uint64 = 1 << 3
	capSetgid uint64 = 1 << 6
	capSetuid uint64 = 1 << 7
)

// SupportsUIDIsolation reports whether the current process can enforce Linux
// multi-UID OS isolation (requires UID 0, required capabilities, and a UID/GID
// namespace mapping that covers weft's [BaseUID..MaxUID] pool).
func SupportsUIDIsolation() (bool, string) {
	if os.Geteuid() != 0 {
		return false, fmt.Sprintf("not running as root (euid=%d)", os.Geteuid())
	}
	if capEff, ok := readEffectiveCapabilities(); ok {
		need := capChown | capFowner | capSetgid | capSetuid
		if capEff&need != need {
			return false, "missing required Linux capabilities (need CAP_CHOWN, CAP_FOWNER, CAP_SETGID, CAP_SETUID)"
		}
	}
	if ok, reason := checkIDMapCoversRange("/proc/self/uid_map", BaseUID, MaxUID); !ok {
		return false, reason
	}
	if ok, reason := checkIDMapCoversRange("/proc/self/gid_map", BaseUID, MaxUID); !ok {
		return false, reason
	}
	return true, ""
}

func readEffectiveCapabilities() (uint64, bool) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "CapEff:") {
			hexStr := strings.TrimSpace(strings.TrimPrefix(line, "CapEff:"))
			if v, err := strconv.ParseUint(hexStr, 16, 64); err == nil {
				return v, true
			}
		}
	}
	return 0, false
}

func checkIDMapCoversRange(path string, minID, maxID uint32) (bool, string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		// /proc not mounted or unreadable; do not falsely reject.
		return true, ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		insideStart, err1 := strconv.ParseUint(fields[0], 10, 64)
		length, err2 := strconv.ParseUint(fields[2], 10, 64)
		if err1 != nil || err2 != nil || length == 0 {
			continue
		}
		insideEnd := insideStart + length - 1
		if insideStart <= uint64(minID) && insideEnd >= uint64(maxID) {
			return true, ""
		}
	}
	return false, fmt.Sprintf("%s does not map weft UID/GID range %d..%d (e.g. rootless container namespace)", path, minID, maxID)
}

// HardenRoot applies strict root-owned directory and file permissions across the
// weft root so unprivileged per-user UIDs cannot read .env, models, agents,
// session logs, or other users' workspaces, while still traversing to their own
// workspace and reading/executing permitted skills.
func HardenRoot(rootDir string) error {
	hardenMu.Lock()
	defer hardenMu.Unlock()

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return fmt.Errorf("resolve root dir: %w", err)
	}

	// Root itself needs execute bit for user UIDs to traverse into data/users/<u >/workspace
	// and skills/<name>, but does not need world-read so users cannot list root contents.
	if err := chmodIgnoreROFS(absRoot, 0o711); err != nil {
		return err
	}

	// Sensitive config and secrets: root-only (0600 / 0700).
	if err := tightenIfExists(filepath.Join(absRoot, ".env"), 0o600, 0, 0); err != nil {
		return err
	}
	if err := tightenIfExists(filepath.Join(absRoot, "models"), 0o700, 0, 0); err != nil {
		return err
	}
	if err := tightenIfExists(filepath.Join(absRoot, "agents"), 0o700, 0, 0); err != nil {
		return err
	}
	if err := tightenIfExists(filepath.Join(absRoot, "mcp_servers"), 0o700, 0, 0); err != nil {
		return err
	}
	if err := tightenIfExists(filepath.Join(absRoot, "channels"), 0o700, 0, 0); err != nil {
		return err
	}

	// Skills directory: traverse-only at top level (0711) so users cannot enumerate
	// ungranted skills, and read-only (0755 dirs, 0644/0755 files) inside each skill
	// so permitted skills and companion scripts can be read/executed but never modified.
	skillsDir := filepath.Join(absRoot, "skills")
	if info, err := os.Lstat(skillsDir); err == nil && info.IsDir() {
		if err := lchownIgnoreROFS(skillsDir, 0, 0); err != nil {
			return err
		}
		if err := chmodIgnoreROFS(skillsDir, 0o711); err != nil {
			return err
		}
		_ = filepath.WalkDir(skillsDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || p == skillsDir {
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			_ = lchownIgnoreROFS(p, 0, 0)
			if d.IsDir() {
				_ = chmodIgnoreROFS(p, 0o755)
				return nil
			}
			if fi, err := d.Info(); err == nil {
				// Ensure world-readable, never group/world-writable; keep executable bits for scripts.
				mode := (fi.Mode().Perm() | 0o444) &^ 0o022
				if fi.Mode().Perm()&0o100 != 0 {
					mode |= 0o111
				}
				_ = chmodIgnoreROFS(p, mode)
			}
			return nil
		})
	}

	// Runtime data directories: traverse-only (0711) to prevent enumerating users or reading .uidmap.json.
	dataDir := filepath.Join(absRoot, "data")
	if err := os.MkdirAll(dataDir, 0o711); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	if err := lchownIgnoreROFS(dataDir, 0, 0); err != nil {
		return err
	}
	if err := chmodIgnoreROFS(dataDir, 0o711); err != nil {
		return err
	}

	usersDir := filepath.Join(dataDir, "users")
	if err := os.MkdirAll(usersDir, 0o711); err != nil {
		return fmt.Errorf("create users dir: %w", err)
	}
	if err := lchownIgnoreROFS(usersDir, 0, 0); err != nil {
		return err
	}
	if err := chmodIgnoreROFS(usersDir, 0o711); err != nil {
		return err
	}
	if err := tightenIfExists(filepath.Join(usersDir, uidMapFileName), 0o600, 0, 0); err != nil {
		return err
	}
	if err := tightenIfExists(filepath.Join(usersDir, uidLockFileName), 0o600, 0, 0); err != nil {
		return err
	}
	// Channel runtime state directory (./data/channels/): strictly root-only (0700 root:root)
	// so unprivileged user bash processes can never read or tamper with threads/dedup/approvals state.
	if err := tightenIfExists(filepath.Join(dataDir, "channels"), 0o700, 0, 0); err != nil {
		return err
	}

	// Sweep pre-existing per-user directories under data/users/ so migrated/host-mounted
	// directories (e.g. data/users/cli/) are never world-accessible before that user runs PrepareUser.
	if entries, rerr := os.ReadDir(usersDir); rerr == nil {
		for _, entry := range entries {
			name := entry.Name()
			full := filepath.Join(usersDir, name)
			if strings.HasPrefix(name, ".prepare-") && strings.HasSuffix(name, ".lock") {
				if err := tightenIfExists(full, 0o600, 0, 0); err != nil {
					return err
				}
				continue
			}
			if !entry.IsDir() || session.ValidateUser(name) != nil {
				continue
			}
			if info, serr := os.Lstat(full); serr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
				if perm := info.Mode().Perm(); perm&0o007 != 0 {
					if err := chmodVerifyROFS(full, perm&^0o007, 0o007); err != nil {
						return err
					}
				}
			}
			for _, f := range []string{"env.json", ".env.lock", "user.yaml", ".user.lock", ".history"} {
				if err := tightenIfExists(filepath.Join(full, f), 0o600, 0, 0); err != nil {
					return err
				}
			}
			if err := tightenIfExists(filepath.Join(full, "sessions"), 0o700, 0, 0); err != nil {
				return err
			}
		}
	}

	return nil
}

// PrepareUser initializes per-user isolated directories and, when active on Linux
// as UID 0, allocates a persistent UID/GID and hardens all directory permissions.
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

	supported, reason := SupportsUIDIsolation()
	if mode == ModeStrict && !supported {
		return nil, fmt.Errorf("strict user isolation unavailable: %s (run container as UID 0 or set --isolation auto)", reason)
	}

	if err := os.MkdirAll(uctx.WorkspaceDir, 0o700); err != nil {
		return nil, fmt.Errorf("create user dir %s: %w", uctx.WorkspaceDir, err)
	}

	iso := &UserIsolation{
		Mode:    mode,
		User:    uctx.User,
		RootDir: absRoot,
		WorkDir: uctx.WorkspaceDir,
	}

	if mode == ModeOff {
		iso.Notice = "UID isolation disabled (mode=off)"
		return iso, nil
	}

	if !supported {
		iso.Notice = reason
		return iso, nil
	}

	homeDir := filepath.Join(uctx.UserDir, "home")
	tmpDir := filepath.Join(uctx.UserDir, "tmp")
	for _, d := range []string{homeDir, tmpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create user dir %s: %w", d, err)
		}
	}
	iso.HomeDir = homeDir
	iso.TmpDir = tmpDir

	if err := HardenRoot(absRoot); err != nil {
		return nil, fmt.Errorf("harden weft root: %w", err)
	}

	uid, err := AllocateUID(absRoot, uctx.User)
	if err != nil {
		return nil, fmt.Errorf("allocate UID for user %q: %w", uctx.User, err)
	}

	// Serialize per-user hardening and directory adoption to prevent TOCTOU races across concurrent startups.
	userLockPath := filepath.Join(session.UsersRoot(absRoot), ".prepare-"+uctx.User+".lock")
	unlockUser, err := lockFile(userLockPath)
	if err != nil {
		return nil, fmt.Errorf("lock user prepare %q: %w", uctx.User, err)
	}
	_ = os.Chmod(userLockPath, 0o600)
	defer unlockUser()

	// User container dir: 0710 root:<user-gid> (rwx--x---).
	// Only this user's GID (and root) can traverse into workspace/home/tmp, and
	// because root owns UserDir the user cannot weaken permissions or list/modify
	// sibling entries such as sessions/ or user.yaml. Even if the user runs
	// `chmod 777` inside workspace, other users are still blocked at UserDir.
	if err := lchownIgnoreROFS(uctx.UserDir, 0, int(uid)); err != nil {
		return nil, err
	}
	if err := chmodVerifyROFS(uctx.UserDir, 0o710, 0o007); err != nil {
		return nil, err
	}
	for _, f := range []string{"user.yaml", ".user.lock", "env.json", ".env.lock", ".history"} {
		if err := tightenIfExists(filepath.Join(uctx.UserDir, f), 0o600, 0, 0); err != nil {
			return nil, err
		}
	}

	// Sessions directory is strictly root-only (0700 0:0) so user bash cannot tamper with logs.
	if err := os.MkdirAll(uctx.SessionsDir, 0o700); err != nil {
		return nil, fmt.Errorf("create sessions dir: %w", err)
	}
	if err := lchownIgnoreROFS(uctx.SessionsDir, 0, 0); err != nil {
		return nil, err
	}
	if err := chmodVerifyROFS(uctx.SessionsDir, 0o700, 0o077); err != nil {
		return nil, err
	}

	// User-owned private directories: 0700 uid:uid.
	for _, dir := range []string{uctx.WorkspaceDir, homeDir, tmpDir} {
		if err := adoptUserOwnedDir(dir, uid); err != nil {
			return nil, fmt.Errorf("prepare user directory %s: %w", dir, err)
		}
	}

	iso.Cred = Credential{UID: uid, GID: uid, Active: true}
	iso.Active = true
	return iso, nil
}

// adoptUserOwnedDir sets dir to 0700 uid:uid. If dir was previously root-owned
// (e.g., migrating an existing workspace), it safely Lchowns root-owned entries
// inside through os.OpenRoot so intermediate symlink swaps cannot escape dir.
func adoptUserOwnedDir(dir string, uid uint32) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s must be a real directory", dir)
	}

	var curUID uint32
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		curUID = st.Uid
	}

	if curUID != uid {
		adoptHostUID := curUID != 0 && (curUID < BaseUID || curUID > MaxUID)
		root, err := os.OpenRoot(dir)
		if err != nil {
			return fmt.Errorf("open root %s: %w", dir, err)
		}
		_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || p == "." {
				return nil
			}
			rel := filepath.FromSlash(p)
			fi, err := root.Lstat(rel)
			if err != nil {
				return nil
			}
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && (st.Uid == 0 || (adoptHostUID && st.Uid == curUID)) {
				_ = root.Lchown(rel, int(uid), int(uid))
			}
			return nil
		})
		_ = root.Close()
	}

	if err := os.Lchown(dir, int(uid), int(uid)); err != nil {
		return fmt.Errorf("lchown %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod %s: %w", dir, err)
	}
	return nil
}

func tightenIfExists(path string, mode os.FileMode, uid, gid int) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		// Validate symlink target (e.g. Kubernetes Secret/ConfigMap mounts) is not group/world accessible.
		targetInfo, serr := os.Stat(path)
		if serr != nil {
			if errors.Is(serr, os.ErrNotExist) {
				return nil
			}
			return serr
		}
		if targetInfo.Mode().Perm()&0o077 != 0 {
			return fmt.Errorf("%s is a symlink whose target has insecure permissions %04o (must not be group/world accessible)", path, targetInfo.Mode().Perm())
		}
		return nil
	}
	if err := lchownIgnoreROFS(path, uid, gid); err != nil {
		return err
	}
	return chmodVerifyROFS(path, mode, 0o077)
}

func chmodVerifyROFS(path string, mode, forbiddenMask os.FileMode) error {
	if err := os.Chmod(path, mode); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if errors.Is(err, syscall.EROFS) {
			info, serr := os.Lstat(path)
			if serr != nil {
				return fmt.Errorf("chmod %s (read-only fs): %w", path, serr)
			}
			if info.Mode().Perm()&forbiddenMask != 0 {
				return fmt.Errorf("read-only %s has insecure permissions %04o (required mode %04o; fix host/mount permissions)", path, info.Mode().Perm(), mode)
			}
			return nil
		}
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

func chmodIgnoreROFS(path string, mode os.FileMode) error {
	if err := os.Chmod(path, mode); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EROFS) {
			return nil
		}
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

func lchownIgnoreROFS(path string, uid, gid int) error {
	if err := os.Lchown(path, uid, gid); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EROFS) {
			return nil
		}
		return fmt.Errorf("lchown %s: %w", path, err)
	}
	return nil
}
