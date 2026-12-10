package channel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	threadsStateFile   = "threads.json"
	dedupStateFile     = "dedup.json"
	approvalsStateFile = "approvals.json"

	defaultDedupTTL     = 15 * time.Minute
	maxDedupEntries     = 4096
)

// ChannelsDataRoot returns <rootDir>/data/channels.
func ChannelsDataRoot(rootDir string) string {
	return filepath.Join(rootDir, "data", "channels")
}

// ChannelStateDir resolves and validates <rootDir>/data/channels/<channelName>.
func ChannelStateDir(rootDir, channelName string) (string, error) {
	if strings.TrimSpace(rootDir) == "" {
		return "", errors.New("root directory is required")
	}
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(channelName), "\\", "/"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("invalid channel name %q for state directory", channelName)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return "", fmt.Errorf("invalid channel name segment %q in %q", seg, channelName)
		}
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", err
	}
	base := ChannelsDataRoot(absRoot)
	target := filepath.Join(base, filepath.FromSlash(cleaned))
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("channel state dir %q escapes %s", channelName, base)
	}
	return target, nil
}

// ThreadBinding maps a channel thread to its active user principal and session ID.
type ThreadBinding struct {
	User      string    `json:"user"`
	SessionID string    `json:"session_id"`
	ChatID    string    `json:"chat_id,omitempty"`
	IsGroup   bool      `json:"is_group,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// StateStore persists per-channel runtime state under ./data/channels/<channel-name>/:
//   - threads.json:   thread_key -> active {user, session_id, chat_id, is_group, updated_at}
//   - dedup.json:     recent processed message IDs (survives container restarts)
//   - approvals.json: sticky per-session tool approvals (survives restarts; cleared on /new)
//
// All directories are created 0700 and state files are atomically written with mode 0600.
type StateStore struct {
	channelName string
	dir         string

	mu        sync.Mutex
	threads   map[string]ThreadBinding
	dedup     map[string]time.Time
	approvals map[string]map[string]bool
}

// OpenStateStore opens (and loads existing JSON state from) ./data/channels/<channelName>/.
func OpenStateStore(rootDir, channelName string) (*StateStore, error) {
	dir, err := ChannelStateDir(rootDir, channelName)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(ChannelsDataRoot(rootDir), 0o700); err != nil {
		return nil, fmt.Errorf("create channels data root: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create channel state dir %s: %w", dir, err)
	}

	s := &StateStore{
		channelName: channelName,
		dir:         dir,
		threads:     make(map[string]ThreadBinding),
		dedup:       make(map[string]time.Time),
		approvals:   make(map[string]map[string]bool),
	}
	if err := s.loadAll(); err != nil {
		return nil, err
	}
	return s, nil
}

// Dir returns the channel's persistent state directory (<rootDir>/data/channels/<channelName>).
func (s *StateStore) Dir() string {
	return s.dir
}

func (s *StateStore) loadAll() error {
	if err := readJSONFileIfExists(filepath.Join(s.dir, threadsStateFile), &s.threads); err != nil {
		return fmt.Errorf("load %s: %w", threadsStateFile, err)
	}
	if s.threads == nil {
		s.threads = make(map[string]ThreadBinding)
	}

	if err := readJSONFileIfExists(filepath.Join(s.dir, dedupStateFile), &s.dedup); err != nil {
		return fmt.Errorf("load %s: %w", dedupStateFile, err)
	}
	if s.dedup == nil {
		s.dedup = make(map[string]time.Time)
	}

	var rawApprovals map[string][]string
	if err := readJSONFileIfExists(filepath.Join(s.dir, approvalsStateFile), &rawApprovals); err != nil {
		return fmt.Errorf("load %s: %w", approvalsStateFile, err)
	}
	for sessKey, toolList := range rawApprovals {
		if len(toolList) == 0 {
			continue
		}
		m := make(map[string]bool, len(toolList))
		for _, tn := range toolList {
			if tn != "" {
				m[tn] = true
			}
		}
		if len(m) > 0 {
			s.approvals[sessKey] = m
		}
	}
	return nil
}

// GetThread looks up the active session binding for threadKey.
func (s *StateStore) GetThread(threadKey string) (ThreadBinding, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.threads[threadKey]
	return b, ok && b.SessionID != ""
}

// SetThread records and atomically persists the active session binding for threadKey.
func (s *StateStore) SetThread(threadKey string, binding ThreadBinding) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if binding.UpdatedAt.IsZero() {
		binding.UpdatedAt = time.Now().UTC()
	}
	s.threads[threadKey] = binding
	return writeJSONFileAtomic(filepath.Join(s.dir, threadsStateFile), s.threads)
}

// MarkSeen records messageID if not seen within ttl, persisting dedup.json atomically.
// Returns true if messageID is new (should be processed), false if it is a duplicate.
func (s *StateStore) MarkSeen(messageID string, ttl time.Duration) bool {
	if messageID == "" {
		return true
	}
	if ttl <= 0 {
		ttl = defaultDedupTTL
	}
	now := time.Now().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	if seenAt, ok := s.dedup[messageID]; ok && now.Sub(seenAt) < ttl {
		return false
	}
	// Prune expired entries whenever the map grows or periodically.
	cutoff := now.Add(-ttl)
	for k, ts := range s.dedup {
		if ts.Before(cutoff) {
			delete(s.dedup, k)
		}
	}
	// If still over cap, evict oldest entries.
	if len(s.dedup) >= maxDedupEntries {
		type kv struct {
			k  string
			ts time.Time
		}
		all := make([]kv, 0, len(s.dedup))
		for k, ts := range s.dedup {
			all = append(all, kv{k: k, ts: ts})
		}
		slices.SortFunc(all, func(a, b kv) int {
			if a.ts.Before(b.ts) {
				return -1
			}
			if b.ts.Before(a.ts) {
				return 1
			}
			return strings.Compare(a.k, b.k)
		})
		for i := 0; i < len(all)-maxDedupEntries+1; i++ {
			delete(s.dedup, all[i].k)
		}
	}
	s.dedup[messageID] = now
	_ = writeJSONFileAtomic(filepath.Join(s.dir, dedupStateFile), s.dedup)
	return true
}

// IsToolApprovedInSession reports whether toolName has sticky session approval.
func (s *StateStore) IsToolApprovedInSession(sessionKey, toolName string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.approvals[sessionKey][toolName]
}

// RecordSessionApproval persists a sticky session-level tool approval.
func (s *StateStore) RecordSessionApproval(sessionKey, toolName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.approvals[sessionKey] == nil {
		s.approvals[sessionKey] = make(map[string]bool)
	}
	s.approvals[sessionKey][toolName] = true
	return s.persistApprovalsLocked()
}

// ClearSessionApprovals removes all sticky approvals for sessionKey and persists.
func (s *StateStore) ClearSessionApprovals(sessionKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.approvals[sessionKey]; !ok {
		return nil
	}
	delete(s.approvals, sessionKey)
	return s.persistApprovalsLocked()
}

func (s *StateStore) persistApprovalsLocked() error {
	serialized := make(map[string][]string, len(s.approvals))
	for k, set := range s.approvals {
		if len(set) == 0 {
			continue
		}
		list := make([]string, 0, len(set))
		for tn := range set {
			list = append(list, tn)
		}
		slices.Sort(list)
		serialized[k] = list
	}
	return writeJSONFileAtomic(filepath.Join(s.dir, approvalsStateFile), serialized)
}

func readJSONFileIfExists(filePath string, dst any) error {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func writeJSONFileAtomic(filePath string, v any) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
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
	if err := os.Rename(tmpName, filePath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
