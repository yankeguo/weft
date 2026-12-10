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
	maxThreadEntries    = 10000
	maxApprovalSessions = 10000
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
	rawSlash := strings.ReplaceAll(strings.TrimSpace(channelName), "\\", "/")
	for _, seg := range strings.Split(strings.TrimPrefix(rawSlash, "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid channel name %q for state directory", channelName)
		}
	}
	cleaned := path.Clean(rawSlash)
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

	mu            sync.Mutex
	threads       map[string]ThreadBinding
	dedup         map[string]time.Time
	approvals     map[string]map[string]bool
	approvalTouch map[string]time.Time
	loadWarnings  []string
	logf          func(format string, args ...any)
}

// OpenStateStore opens (and loads existing JSON state from) ./data/channels/<channelName>/.
// Corrupt JSON state files are quarantined to <file>.corrupt-<timestamp> so daemon startup
// recovers gracefully rather than bricking.
func OpenStateStore(rootDir, channelName string) (*StateStore, error) {
	dir, err := ChannelStateDir(rootDir, channelName)
	if err != nil {
		return nil, err
	}
	channelsRoot := ChannelsDataRoot(rootDir)
	if err := os.MkdirAll(channelsRoot, 0o700); err != nil {
		return nil, fmt.Errorf("create channels data root: %w", err)
	}
	_ = os.Chmod(channelsRoot, 0o700)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create channel state dir %s: %w", dir, err)
	}
	_ = os.Chmod(dir, 0o700)

	s := &StateStore{
		channelName:   channelName,
		dir:           dir,
		threads:       make(map[string]ThreadBinding),
		dedup:         make(map[string]time.Time),
		approvals:     make(map[string]map[string]bool),
		approvalTouch: make(map[string]time.Time),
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

// LoadWarnings returns any non-fatal recovery warnings recorded while opening state files
// (for example, when a corrupt JSON state file was quarantined).
func (s *StateStore) LoadWarnings() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.loadWarnings)
}

// SetLogger attaches a synchronized logger callback for persistence diagnostics.
func (s *StateStore) SetLogger(fn func(format string, args ...any)) {
	s.mu.Lock()
	s.logf = fn
	s.mu.Unlock()
}

func (s *StateStore) warnf(format string, args ...any) {
	if s.logf != nil {
		s.logf(format, args...)
	}
}

func (s *StateStore) loadAll() error {
	now := time.Now().UTC()

	threadsPath := filepath.Join(s.dir, threadsStateFile)
	if err := readJSONFileIfExists(threadsPath, &s.threads); err != nil {
		if qErr := s.quarantineCorruptFile(threadsPath, err); qErr != nil {
			return fmt.Errorf("load %s: %w", threadsStateFile, err)
		}
		s.threads = make(map[string]ThreadBinding)
	}
	if s.threads == nil {
		s.threads = make(map[string]ThreadBinding)
	}

	dedupPath := filepath.Join(s.dir, dedupStateFile)
	if err := readJSONFileIfExists(dedupPath, &s.dedup); err != nil {
		if qErr := s.quarantineCorruptFile(dedupPath, err); qErr != nil {
			return fmt.Errorf("load %s: %w", dedupStateFile, err)
		}
		s.dedup = make(map[string]time.Time)
	}
	if s.dedup == nil {
		s.dedup = make(map[string]time.Time)
	} else {
		cutoff := now.Add(-defaultDedupTTL)
		for k, ts := range s.dedup {
			if ts.Before(cutoff) {
				delete(s.dedup, k)
			}
		}
	}

	approvalsPath := filepath.Join(s.dir, approvalsStateFile)
	var rawApprovals map[string][]string
	if err := readJSONFileIfExists(approvalsPath, &rawApprovals); err != nil {
		if qErr := s.quarantineCorruptFile(approvalsPath, err); qErr != nil {
			return fmt.Errorf("load %s: %w", approvalsStateFile, err)
		}
		rawApprovals = nil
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
			s.approvalTouch[sessKey] = now
		}
	}
	return nil
}

func (s *StateStore) quarantineCorruptFile(filePath string, parseErr error) error {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	var invalidErr *json.InvalidUnmarshalError
	if !errors.As(parseErr, &syntaxErr) && !errors.As(parseErr, &typeErr) && !errors.As(parseErr, &invalidErr) {
		// Also quarantine generic JSON decode errors (e.g. truncated UTF-8 or time.Time parse errors)
		// as long as the file is readable and not a permission/IO error.
		if errors.Is(parseErr, os.ErrPermission) || errors.Is(parseErr, os.ErrNotExist) {
			return parseErr
		}
	}
	backup := fmt.Sprintf("%s.corrupt-%s", filePath, time.Now().UTC().Format("20060102-150405.000"))
	if err := os.Rename(filePath, backup); err != nil {
		return err
	}
	_ = syncDir(filepath.Dir(filePath))
	msg := fmt.Sprintf("[channel:%s] quarantined corrupt state file %s -> %s (%v)", s.channelName, filepath.Base(filePath), filepath.Base(backup), parseErr)
	s.loadWarnings = append(s.loadWarnings, msg)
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
// In-memory state is updated only after the atomic disk write succeeds.
func (s *StateStore) SetThread(threadKey string, binding ThreadBinding) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if binding.UpdatedAt.IsZero() {
		binding.UpdatedAt = time.Now().UTC()
	}

	next := make(map[string]ThreadBinding, len(s.threads)+1)
	for k, v := range s.threads {
		next[k] = v
	}
	next[threadKey] = binding
	if len(next) > maxThreadEntries {
		pruneOldestThreads(next, maxThreadEntries)
	}
	if err := writeJSONFileAtomic(filepath.Join(s.dir, threadsStateFile), next); err != nil {
		return err
	}
	s.threads = next
	return nil
}

func pruneOldestThreads(m map[string]ThreadBinding, maxKeep int) {
	if len(m) <= maxKeep {
		return
	}
	type kv struct {
		k  string
		ts time.Time
	}
	all := make([]kv, 0, len(m))
	for k, b := range m {
		all = append(all, kv{k: k, ts: b.UpdatedAt})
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
	for i := 0; i < len(all)-maxKeep; i++ {
		delete(m, all[i].k)
	}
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
	if err := writeJSONFileAtomic(filepath.Join(s.dir, dedupStateFile), s.dedup); err != nil {
		s.warnf("[channel:%s] persist %s failed: %v", s.channelName, dedupStateFile, err)
	}
	return true
}

// IsToolApprovedInSession reports whether toolName has sticky session approval.
func (s *StateStore) IsToolApprovedInSession(sessionKey, toolName string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.approvals[sessionKey][toolName]
}

// RecordSessionApproval persists a sticky session-level tool approval.
// In-memory state is updated only after the atomic disk write succeeds.
func (s *StateStore) RecordSessionApproval(sessionKey, toolName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	next := cloneApprovalsMap(s.approvals)
	nextTouch := make(map[string]time.Time, len(s.approvalTouch)+1)
	for k, ts := range s.approvalTouch {
		nextTouch[k] = ts
	}
	if next[sessionKey] == nil {
		next[sessionKey] = make(map[string]bool)
	}
	next[sessionKey][toolName] = true
	nextTouch[sessionKey] = now

	if len(next) > maxApprovalSessions {
		pruneOldestApprovals(next, nextTouch, maxApprovalSessions)
	}
	if err := s.writeApprovals(next); err != nil {
		return err
	}
	s.approvals = next
	s.approvalTouch = nextTouch
	return nil
}

// ClearSessionApprovals removes all sticky approvals for sessionKey and persists.
// In-memory state is updated only after the atomic disk write succeeds.
func (s *StateStore) ClearSessionApprovals(sessionKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.approvals[sessionKey]; !ok {
		return nil
	}
	next := cloneApprovalsMap(s.approvals)
	delete(next, sessionKey)
	if err := s.writeApprovals(next); err != nil {
		return err
	}
	s.approvals = next
	delete(s.approvalTouch, sessionKey)
	return nil
}

func cloneApprovalsMap(src map[string]map[string]bool) map[string]map[string]bool {
	dst := make(map[string]map[string]bool, len(src))
	for k, set := range src {
		cp := make(map[string]bool, len(set))
		for tn, v := range set {
			cp[tn] = v
		}
		dst[k] = cp
	}
	return dst
}

func pruneOldestApprovals(approvals map[string]map[string]bool, touched map[string]time.Time, maxKeep int) {
	if len(approvals) <= maxKeep {
		return
	}
	type kv struct {
		k  string
		ts time.Time
	}
	all := make([]kv, 0, len(approvals))
	for k := range approvals {
		all = append(all, kv{k: k, ts: touched[k]})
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
	for i := 0; i < len(all)-maxKeep; i++ {
		delete(approvals, all[i].k)
		delete(touched, all[i].k)
	}
}

func (s *StateStore) writeApprovals(approvals map[string]map[string]bool) error {
	serialized := make(map[string][]string, len(approvals))
	for k, set := range approvals {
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
	_ = syncDir(dir)
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}
