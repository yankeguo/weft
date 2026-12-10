package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/yankeguo/weft/internal/session"
)

const (
	// BaseUID is the first Linux UID/GID allocated to weft users, safely above
	// standard system and interactive login UID ranges and below nobody (65534).
	BaseUID uint32 = 20000
	// MaxUID is the inclusive upper bound of the weft UID/GID pool.
	MaxUID uint32 = 60000

	uidMapFileName  = ".uidmap.json"
	uidLockFileName = ".uidmap.lock"
)

type uidMapData struct {
	NextUID uint32            `json:"next_uid"`
	Users   map[string]uint32 `json:"users"`
}

var uidMapMu sync.Mutex

// UIDMapPath returns the path to <rootDir>/data/users/.uidmap.json.
func UIDMapPath(rootDir string) string {
	return filepath.Join(session.UsersRoot(rootDir), uidMapFileName)
}

// LookupUID returns the persisted UID for user without allocating a new entry.
func LookupUID(rootDir, user string) (uint32, bool, error) {
	if err := session.ValidateUser(user); err != nil {
		return 0, false, err
	}
	raw, err := os.ReadFile(UIDMapPath(rootDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	var data uidMapData
	if err := json.Unmarshal(raw, &data); err != nil {
		return 0, false, fmt.Errorf("parse %s: %w", UIDMapPath(rootDir), err)
	}
	uid, ok := data.Users[user]
	if ok && (uid < BaseUID || uid > MaxUID) {
		return 0, false, fmt.Errorf("corrupt %s: UID %d for user %q is outside [%d..%d]", UIDMapPath(rootDir), uid, user, BaseUID, MaxUID)
	}
	return uid, ok, nil
}

// AllocateUID returns the persistent Linux UID/GID assigned to user under rootDir,
// allocating and atomically persisting a new collision-free UID if needed.
// Concurrency across processes is coordinated via flock on data/users/.uidmap.lock.
func AllocateUID(rootDir, user string) (uint32, error) {
	if err := session.ValidateUser(user); err != nil {
		return 0, err
	}
	usersDir := session.UsersRoot(rootDir)
	if err := os.MkdirAll(usersDir, 0o711); err != nil {
		return 0, fmt.Errorf("create users dir: %w", err)
	}

	uidMapMu.Lock()
	defer uidMapMu.Unlock()

	lockPath := filepath.Join(usersDir, uidLockFileName)
	unlock, err := lockFile(lockPath)
	if err != nil {
		return 0, err
	}
	defer unlock()
	_ = os.Chmod(lockPath, 0o600)

	mapPath := filepath.Join(usersDir, uidMapFileName)
	data := uidMapData{
		NextUID: BaseUID,
		Users:   make(map[string]uint32),
	}
	if raw, err := os.ReadFile(mapPath); err == nil {
		if err := json.Unmarshal(raw, &data); err != nil {
			return 0, fmt.Errorf("parse %s: %w", mapPath, err)
		}
		if data.Users == nil {
			data.Users = make(map[string]uint32)
		}
		if data.NextUID < BaseUID {
			data.NextUID = BaseUID
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("read %s: %w", mapPath, err)
	}

	if existing, ok := data.Users[user]; ok && existing >= BaseUID && existing <= MaxUID {
		return existing, nil
	}

	used := make(map[uint32]bool, len(data.Users))
	for _, u := range data.Users {
		used[u] = true
	}

	candidate := data.NextUID
	for candidate <= MaxUID && (used[candidate] || isSystemUIDOrGID(candidate)) {
		candidate++
	}
	if candidate > MaxUID {
		return 0, fmt.Errorf("weft UID pool exhausted (%d..%d)", BaseUID, MaxUID)
	}

	data.Users[user] = candidate
	data.NextUID = candidate + 1

	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return 0, fmt.Errorf("encode uidmap: %w", err)
	}
	encoded = append(encoded, '\n')

	if err := writeRootOwnedAtomic(mapPath, encoded, 0o600); err != nil {
		return 0, fmt.Errorf("persist %s: %w", mapPath, err)
	}
	return candidate, nil
}

func writeRootOwnedAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".uidmap-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func isSystemUIDOrGID(id uint32) bool {
	s := strconv.FormatUint(uint64(id), 10)
	if _, err := user.LookupId(s); err == nil {
		return true
	}
	if _, err := user.LookupGroupId(s); err == nil {
		return true
	}
	return false
}
