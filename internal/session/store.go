package session

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yankeguo/weft/internal/llm"
)

const (
	sessionLogFile  = "session.jsonl"
	assetsDirName   = "assets"
	threadIndexFile = ".threads.json"

	// MaxAssetBytes limits the size of a single stored session asset (20 MiB).
	MaxAssetBytes = 20 * 1024 * 1024
)

// Meta stores session-level metadata recorded at the head of session.jsonl.
type Meta struct {
	ID        string    `json:"id"`
	User      string    `json:"user"`
	Channel   string    `json:"channel,omitempty"`
	ThreadKey string    `json:"thread_key,omitempty"`
	Agent     string    `json:"agent"`
	Model     string    `json:"model"`
	WorkDir   string    `json:"workdir"`
	Title     string    `json:"title,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// EventType identifies the kind of record appended to session.jsonl.
type EventType string

const (
	EventMeta        EventType = "meta"
	EventMessage     EventType = "message"
	EventAgentSwitch EventType = "agent_switch"
	EventUsage       EventType = "usage"
)

// Event is a single JSONL line persisted inside session.jsonl.
type Event struct {
	Type      EventType    `json:"type"`
	Timestamp time.Time    `json:"timestamp"`
	Meta      *Meta        `json:"meta,omitempty"`
	Message   *llm.Message `json:"message,omitempty"`
	Model     string       `json:"model,omitempty"`
	Agent     string       `json:"agent,omitempty"`
	Usage     *llm.Usage   `json:"usage,omitempty"`
	Title     string       `json:"title,omitempty"`
}

// Session represents an in-memory conversation backed by data/users/<user>/sessions/<id>/.
type Session struct {
	Meta     Meta
	Dir      string
	Messages []llm.Message
	Usage    llm.Usage
}

// LogPath returns the absolute path to session.jsonl.
func (s *Session) LogPath() string {
	return filepath.Join(s.Dir, sessionLogFile)
}

// AssetsDir returns the absolute path to the session's assets directory.
func (s *Session) AssetsDir() string {
	return filepath.Join(s.Dir, assetsDirName)
}

// AssetCount returns the number of files currently stored in this session's assets directory.
func (s *Session) AssetCount() int {
	entries, err := os.ReadDir(s.AssetsDir())
	if err != nil {
		return 0
	}
	count := 0
	for _, e := range entries {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			count++
		}
	}
	return count
}

// SaveAsset stores binary data into <session-dir>/assets/<sha256[:16]><ext> with per-session dedup.
// It returns a portable relative path (e.g. "assets/a1b2c3d4e5f67890.png").
func (s *Session) SaveAsset(data []byte, mimeType, origName string) (string, error) {
	if len(data) == 0 {
		return "", errors.New("asset data is empty")
	}
	if len(data) > MaxAssetBytes {
		return "", fmt.Errorf("asset exceeds maximum allowed size of %d bytes", MaxAssetBytes)
	}
	if err := os.MkdirAll(s.AssetsDir(), 0o700); err != nil {
		return "", fmt.Errorf("create session assets dir: %w", err)
	}

	sum := sha256.Sum256(data)
	hashPrefix := hex.EncodeToString(sum[:8]) // 16 hex chars
	ext := inferAssetExtension(mimeType, origName)
	fileName := hashPrefix + ext
	fullPath := filepath.Join(s.AssetsDir(), fileName)

	if _, err := os.Stat(fullPath); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat asset %s: %w", fullPath, err)
		}
		tmp, err := os.CreateTemp(s.AssetsDir(), ".asset-*")
		if err != nil {
			return "", fmt.Errorf("create temp asset: %w", err)
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(data); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return "", fmt.Errorf("write asset: %w", err)
		}
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return "", fmt.Errorf("sync asset: %w", err)
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmpName)
			return "", err
		}
		if err := os.Rename(tmpName, fullPath); err != nil {
			os.Remove(tmpName)
			return "", fmt.Errorf("commit asset: %w", err)
		}
	}

	return assetsDirName + "/" + fileName, nil
}

// ReadAsset reads a stored asset by relative path (strictly confined via os.OpenRoot to this session's assets dir).
func (s *Session) ReadAsset(relPath string) ([]byte, error) {
	cleanRel := filepath.Clean(filepath.FromSlash(relPath))
	if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, "..") {
		return nil, fmt.Errorf("invalid asset path %q", relPath)
	}
	assetsRoot := filepath.Clean(s.AssetsDir())
	fullPath := filepath.Join(s.Dir, cleanRel)
	relToAssets, err := filepath.Rel(assetsRoot, fullPath)
	if err != nil || strings.HasPrefix(relToAssets, "..") || relToAssets == "." {
		return nil, fmt.Errorf("asset path %q escapes session assets directory", relPath)
	}
	root, err := os.OpenRoot(assetsRoot)
	if err != nil {
		return nil, fmt.Errorf("open session assets root: %w", err)
	}
	defer root.Close()

	f, err := root.OpenFile(filepath.ToSlash(relToAssets), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("asset %q is not a regular file", relPath)
	}
	if info.Size() > MaxAssetBytes {
		return nil, fmt.Errorf("asset %q exceeds maximum allowed size of %d bytes", relPath, MaxAssetBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxAssetBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxAssetBytes {
		return nil, fmt.Errorf("asset %q exceeds maximum allowed size of %d bytes", relPath, MaxAssetBytes)
	}
	return data, nil
}

// PersistAssets saves any in-memory PartImage payloads into session assets and records AssetPath.
func (s *Session) PersistAssets(msg *llm.Message) error {
	return s.persistParts(msg.Parts)
}

func (s *Session) persistParts(parts []llm.ContentPart) error {
	for i := range parts {
		p := &parts[i]
		if p.Type == llm.PartImage && len(p.Data) > 0 && p.AssetPath == "" {
			rel, err := s.SaveAsset(p.Data, p.MIMEType, p.OrigName)
			if err != nil {
				return err
			}
			p.AssetPath = rel
			p.Size = int64(len(p.Data))
		}
		if p.Type == llm.PartToolResult && len(p.ToolResult) > 0 {
			if err := s.persistParts(p.ToolResult); err != nil {
				return err
			}
		}
	}
	return nil
}

// HydrateMessages returns a deep copy of msgs with image bytes lazily loaded from session assets.
func (s *Session) HydrateMessages(msgs []llm.Message) ([]llm.Message, error) {
	out := make([]llm.Message, len(msgs))
	for i, m := range msgs {
		parts, err := s.hydrateParts(m.Parts)
		if err != nil {
			return nil, err
		}
		out[i] = llm.Message{Role: m.Role, Parts: parts}
	}
	return out, nil
}

func (s *Session) hydrateParts(parts []llm.ContentPart) ([]llm.ContentPart, error) {
	out := make([]llm.ContentPart, len(parts))
	for i, p := range parts {
		cp := p
		if cp.Type == llm.PartImage && len(cp.Data) == 0 && cp.AssetPath != "" {
			data, err := s.ReadAsset(cp.AssetPath)
			if err != nil {
				return nil, fmt.Errorf("read session asset %s: %w", cp.AssetPath, err)
			}
			cp.Data = data
			if cp.Size == 0 {
				cp.Size = int64(len(data))
			}
		}
		if cp.Type == llm.PartToolResult && len(cp.ToolResult) > 0 {
			sub, err := s.hydrateParts(cp.ToolResult)
			if err != nil {
				return nil, err
			}
			cp.ToolResult = sub
		}
		out[i] = cp
	}
	return out, nil
}

// Summary contains lightweight session metadata for listing without reading assets.
type Summary struct {
	Meta         Meta
	MessageCount int
	AssetCount   int
	Usage        llm.Usage
}

// Store manages per-user sessions under <RootDir>/data/users/<user>/sessions/.
type Store struct {
	RootDir string

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewStore creates a session Store rooted at rootDir.
func NewStore(rootDir string) *Store {
	return &Store{
		RootDir: rootDir,
		locks:   make(map[string]*sync.Mutex),
	}
}

// Lock acquires an in-process per-(user, sessionID) mutex to serialize concurrent turns.
func (st *Store) Lock(user, sessionID string) func() {
	key := user + "/" + sessionID
	st.mu.Lock()
	m, ok := st.locks[key]
	if !ok {
		m = &sync.Mutex{}
		st.locks[key] = m
	}
	st.mu.Unlock()

	m.Lock()
	return m.Unlock
}

// Create initializes a new session directory and writes the initial metadata event.
func (st *Store) Create(uctx *UserContext, meta Meta) (*Session, error) {
	if uctx == nil {
		return nil, errors.New("user context is nil")
	}
	if err := ValidateUser(uctx.User); err != nil {
		return nil, err
	}
	autoID := meta.ID == ""
	if autoID {
		meta.ID = generateSessionID()
	}
	if err := ValidateSessionID(meta.ID); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	meta.User = uctx.User
	if meta.WorkDir == "" {
		meta.WorkDir = uctx.WorkDir
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = now
	}
	meta.UpdatedAt = now

	if err := os.MkdirAll(uctx.SessionsDir, 0o700); err != nil {
		return nil, fmt.Errorf("create sessions dir: %w", err)
	}
	var sessDir string
	for attempt := 0; attempt < 8; attempt++ {
		sessDir = filepath.Join(uctx.SessionsDir, meta.ID)
		err := os.Mkdir(sessDir, 0o700)
		if err == nil {
			break
		}
		if errors.Is(err, os.ErrExist) && autoID && attempt+1 < 8 {
			meta.ID = generateSessionID()
			continue
		}
		return nil, fmt.Errorf("create session dir: %w", err)
	}

	sess := &Session{
		Meta: meta,
		Dir:  sessDir,
	}
	if err := st.appendEvent(sess, Event{
		Type:      EventMeta,
		Timestamp: now,
		Meta:      &meta,
	}); err != nil {
		_ = os.RemoveAll(sessDir)
		return nil, err
	}
	return sess, nil
}

// AppendMessage persists any in-memory images as session assets and appends the message to session.jsonl.
func (st *Store) AppendMessage(sess *Session, msg llm.Message) error {
	if err := sess.PersistAssets(&msg); err != nil {
		return err
	}
	now := time.Now().UTC()
	var titleUpdate string
	if sess.Meta.Title == "" && msg.Role == llm.RoleUser {
		if t := summarizeTitle(msg.TextContent()); t != "" {
			titleUpdate = t
		}
	}
	if err := st.appendEvent(sess, Event{
		Type:      EventMessage,
		Timestamp: now,
		Message:   &msg,
		Title:     titleUpdate,
	}); err != nil {
		return err
	}
	if titleUpdate != "" {
		sess.Meta.Title = titleUpdate
	}
	sess.Meta.UpdatedAt = now
	sess.Messages = append(sess.Messages, msg)
	return nil
}

// AppendAgentSwitch records an agent change (and its bound model) in the session log.
func (st *Store) AppendAgentSwitch(sess *Session, agent, model string) error {
	now := time.Now().UTC()
	if err := st.appendEvent(sess, Event{
		Type:      EventAgentSwitch,
		Timestamp: now,
		Agent:     agent,
		Model:     model,
	}); err != nil {
		return err
	}
	sess.Meta.Agent = agent
	if model != "" {
		sess.Meta.Model = model
	}
	sess.Meta.UpdatedAt = now
	return nil
}

// AppendUsage records token accounting for a turn.
func (st *Store) AppendUsage(sess *Session, usage llm.Usage) error {
	now := time.Now().UTC()
	if err := st.appendEvent(sess, Event{
		Type:      EventUsage,
		Timestamp: now,
		Usage:     &usage,
	}); err != nil {
		return err
	}
	sess.Usage.Add(usage)
	sess.Meta.UpdatedAt = now
	return nil
}

func (st *Store) appendEvent(sess *Session, ev Event) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal session event: %w", err)
	}
	f, err := os.OpenFile(sess.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open session log: %w", err)
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("write session log: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close session log: %w", err)
	}
	return nil
}

// Load replays session.jsonl for the given user and session ID without reading binary assets.
func (st *Store) Load(user, id string) (*Session, error) {
	user = normalizeUser(user)
	if err := ValidateUser(user); err != nil {
		return nil, err
	}
	if err := ValidateSessionID(id); err != nil {
		return nil, err
	}

	sessDir := filepath.Join(UsersRoot(st.RootDir), user, "sessions", id)
	logPath := filepath.Join(sessDir, sessionLogFile)
	f, err := os.Open(logPath)
	if err != nil {
		return nil, fmt.Errorf("open session %s/%s: %w", user, id, err)
	}
	defer f.Close()

	sess := &Session{
		Dir: sessDir,
		Meta: Meta{
			ID:   id,
			User: user,
		},
	}

	br := bufio.NewReaderSize(f, 64*1024)
	lineNum := 0
	for {
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			lineNum++
			trimmed := strings.TrimSpace(string(lineBytes))
			if trimmed != "" {
				var ev Event
				if jerr := json.Unmarshal([]byte(trimmed), &ev); jerr != nil {
					return nil, fmt.Errorf("parse %s line %d: %w", logPath, lineNum, jerr)
				}
				if !ev.Timestamp.IsZero() && ev.Timestamp.After(sess.Meta.UpdatedAt) {
					sess.Meta.UpdatedAt = ev.Timestamp
				}
				switch ev.Type {
				case EventMeta:
					if ev.Meta != nil {
						prevUpdated := sess.Meta.UpdatedAt
						sess.Meta = *ev.Meta
						if prevUpdated.After(sess.Meta.UpdatedAt) {
							sess.Meta.UpdatedAt = prevUpdated
						}
						if sess.Meta.ID == "" {
							sess.Meta.ID = id
						}
						if sess.Meta.User == "" {
							sess.Meta.User = user
						}
					}
				case EventMessage:
					if ev.Message != nil {
						sess.Messages = append(sess.Messages, *ev.Message)
					}
					if ev.Title != "" && sess.Meta.Title == "" {
						sess.Meta.Title = ev.Title
					}
				case EventAgentSwitch:
					if ev.Agent != "" {
						sess.Meta.Agent = ev.Agent
					}
					if ev.Model != "" {
						sess.Meta.Model = ev.Model
					}
				case EventUsage:
					if ev.Usage != nil {
						sess.Usage.Add(*ev.Usage)
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("read %s: %w", logPath, err)
		}
	}

	return sess, nil
}

// Latest returns the most recently updated session for user.
func (st *Store) Latest(user string) (*Session, error) {
	user = normalizeUser(user)
	summaries, err := st.List(user)
	if err != nil {
		return nil, err
	}
	if len(summaries) == 0 {
		return nil, fmt.Errorf("no sessions found for user %q", user)
	}
	return st.Load(user, summaries[0].Meta.ID)
}

// List returns summaries for all sessions belonging to user, sorted newest-first.
func (st *Store) List(user string) ([]Summary, error) {
	user = normalizeUser(user)
	if err := ValidateUser(user); err != nil {
		return nil, err
	}
	sessionsDir := filepath.Join(UsersRoot(st.RootDir), user, "sessions")
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	var out []Summary
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		sum, err := st.loadSummary(user, entry.Name())
		if err != nil {
			continue
		}
		out = append(out, sum)
	}

	slices.SortFunc(out, func(a, b Summary) int {
		at := a.Meta.UpdatedAt
		if at.IsZero() {
			at = a.Meta.CreatedAt
		}
		bt := b.Meta.UpdatedAt
		if bt.IsZero() {
			bt = b.Meta.CreatedAt
		}
		if bt.After(at) {
			return 1
		}
		if at.After(bt) {
			return -1
		}
		return strings.Compare(b.Meta.ID, a.Meta.ID)
	})
	return out, nil
}

// loadSummary scans session.jsonl extracting only lightweight metadata, counts, and usage
// without deserializing full message payloads.
func (st *Store) loadSummary(user, id string) (Summary, error) {
	if err := ValidateSessionID(id); err != nil {
		return Summary{}, err
	}
	sessDir := filepath.Join(UsersRoot(st.RootDir), user, "sessions", id)
	logPath := filepath.Join(sessDir, sessionLogFile)
	f, err := os.Open(logPath)
	if err != nil {
		return Summary{}, err
	}
	defer f.Close()

	type lightEvent struct {
		Type      EventType       `json:"type"`
		Timestamp time.Time       `json:"timestamp"`
		Meta      *Meta           `json:"meta,omitempty"`
		Model     string          `json:"model,omitempty"`
		Agent     string          `json:"agent,omitempty"`
		Usage     *llm.Usage      `json:"usage,omitempty"`
		Title     string          `json:"title,omitempty"`
		HasMsg    json.RawMessage `json:"message,omitempty"`
	}

	sess := Session{
		Dir: sessDir,
		Meta: Meta{
			ID:   id,
			User: user,
		},
	}
	msgCount := 0
	br := bufio.NewReaderSize(f, 32*1024)
	for {
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			trimmed := strings.TrimSpace(string(lineBytes))
			if trimmed != "" {
				var ev lightEvent
				if jerr := json.Unmarshal([]byte(trimmed), &ev); jerr != nil {
					return Summary{}, jerr
				}
				if !ev.Timestamp.IsZero() && ev.Timestamp.After(sess.Meta.UpdatedAt) {
					sess.Meta.UpdatedAt = ev.Timestamp
				}
				switch ev.Type {
				case EventMeta:
					if ev.Meta != nil {
						prevUpdated := sess.Meta.UpdatedAt
						sess.Meta = *ev.Meta
						if prevUpdated.After(sess.Meta.UpdatedAt) {
							sess.Meta.UpdatedAt = prevUpdated
						}
						if sess.Meta.ID == "" {
							sess.Meta.ID = id
						}
						if sess.Meta.User == "" {
							sess.Meta.User = user
						}
					}
				case EventMessage:
					if len(ev.HasMsg) > 0 && string(ev.HasMsg) != "null" {
						msgCount++
					}
					if ev.Title != "" && sess.Meta.Title == "" {
						sess.Meta.Title = ev.Title
					}
				case EventAgentSwitch:
					if ev.Agent != "" {
						sess.Meta.Agent = ev.Agent
					}
					if ev.Model != "" {
						sess.Meta.Model = ev.Model
					}
				case EventUsage:
					if ev.Usage != nil {
						sess.Usage.Add(*ev.Usage)
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return Summary{}, err
		}
	}

	return Summary{
		Meta:         sess.Meta,
		MessageCount: msgCount,
		AssetCount:   sess.AssetCount(),
		Usage:        sess.Usage,
	}, nil
}

// ListUsers returns all discovered user directories under <RootDir>/data/users/.
func (st *Store) ListUsers() ([]string, error) {
	usersDir := UsersRoot(st.RootDir)
	entries, err := os.ReadDir(usersDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var users []string
	for _, e := range entries {
		if e.IsDir() && ValidateUser(e.Name()) == nil {
			users = append(users, e.Name())
		}
	}
	slices.Sort(users)
	return users, nil
}

// ResolveOrCreateThread resolves the active session bound to (channel, threadKey)
// for uctx, creating and binding a new session when none exists or the previous session
// was deleted. It returns (session, created, error).
func (st *Store) ResolveOrCreateThread(uctx *UserContext, channel, threadKey, agentName, modelName string) (*Session, bool, error) {
	if uctx == nil {
		return nil, false, errors.New("user context is nil")
	}
	unlock := st.lockThreadIndex(uctx.User)
	defer unlock()

	key := threadBindingKey(channel, threadKey)
	idx, err := st.loadThreadIndex(uctx.SessionsDir)
	if err != nil {
		return nil, false, err
	}
	if sessID, ok := idx[key]; ok && sessID != "" {
		if sess, err := st.Load(uctx.User, sessID); err == nil {
			return sess, false, nil
		}
	}

	sess, err := st.Create(uctx, Meta{
		Channel:   channel,
		ThreadKey: threadKey,
		Agent:     agentName,
		Model:     modelName,
		WorkDir:   uctx.WorkDir,
	})
	if err != nil {
		return nil, false, err
	}
	idx[key] = sess.Meta.ID
	if err := st.saveThreadIndex(uctx.SessionsDir, idx); err != nil {
		return nil, false, err
	}
	return sess, true, nil
}

// ResetThread creates a fresh session for (channel, threadKey) and updates the thread
// binding while preserving any previously persisted session directories on disk.
func (st *Store) ResetThread(uctx *UserContext, channel, threadKey, agentName, modelName string) (*Session, error) {
	if uctx == nil {
		return nil, errors.New("user context is nil")
	}
	unlock := st.lockThreadIndex(uctx.User)
	defer unlock()

	idx, err := st.loadThreadIndex(uctx.SessionsDir)
	if err != nil {
		return nil, err
	}
	sess, err := st.Create(uctx, Meta{
		Channel:   channel,
		ThreadKey: threadKey,
		Agent:     agentName,
		Model:     modelName,
		WorkDir:   uctx.WorkDir,
	})
	if err != nil {
		return nil, err
	}
	idx[threadBindingKey(channel, threadKey)] = sess.Meta.ID
	if err := st.saveThreadIndex(uctx.SessionsDir, idx); err != nil {
		return nil, err
	}
	return sess, nil
}

// LookupThreadSessionID returns the currently bound session ID for (channel, threadKey), if any.
func (st *Store) LookupThreadSessionID(uctx *UserContext, channel, threadKey string) (string, bool) {
	if uctx == nil {
		return "", false
	}
	unlock := st.lockThreadIndex(uctx.User)
	defer unlock()

	idx, err := st.loadThreadIndex(uctx.SessionsDir)
	if err != nil {
		return "", false
	}
	id, ok := idx[threadBindingKey(channel, threadKey)]
	return id, ok && id != ""
}

func threadBindingKey(channel, threadKey string) string {
	return strings.TrimSpace(channel) + "\x00" + strings.TrimSpace(threadKey)
}

func (st *Store) lockThreadIndex(user string) func() {
	return st.Lock(user, "__threads__")
}

func (st *Store) loadThreadIndex(sessionsDir string) (map[string]string, error) {
	idx := make(map[string]string)
	p := filepath.Join(sessionsDir, threadIndexFile)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return idx, nil
		}
		return nil, fmt.Errorf("read thread index: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return idx, nil
	}
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, fmt.Errorf("parse thread index: %w", err)
	}
	return idx, nil
}

func (st *Store) saveThreadIndex(sessionsDir string, idx map[string]string) error {
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		return fmt.Errorf("create sessions dir: %w", err)
	}
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal thread index: %w", err)
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(sessionsDir, ".threads-*")
	if err != nil {
		return fmt.Errorf("create temp thread index: %w", err)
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
	target := filepath.Join(sessionsDir, threadIndexFile)
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("commit thread index: %w", err)
	}
	return nil
}

// Delete removes an entire session directory including session.jsonl and assets/.
func (st *Store) Delete(user, id string) error {
	user = normalizeUser(user)
	if err := ValidateUser(user); err != nil {
		return err
	}
	if err := ValidateSessionID(id); err != nil {
		return err
	}
	unlock := st.Lock(user, id)
	defer unlock()

	sessDir := filepath.Join(UsersRoot(st.RootDir), user, "sessions", id)
	if _, err := os.Stat(sessDir); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("session %s/%s not found", user, id)
	}
	return os.RemoveAll(sessDir)
}

func normalizeUser(user string) string {
	user = strings.TrimSpace(user)
	if user == "" {
		return DefaultUser
	}
	return user
}

func generateSessionID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s", time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

func inferAssetExtension(mimeType, origName string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	}
	if ext := strings.ToLower(filepath.Ext(origName)); isSafeExt(ext) {
		return ext
	}
	if exts, err := mime.ExtensionsByType(mimeType); err == nil && len(exts) > 0 && isSafeExt(exts[0]) {
		return exts[0]
	}
	return ".bin"
}

func isSafeExt(ext string) bool {
	if len(ext) < 2 || len(ext) > 10 || ext[0] != '.' {
		return false
	}
	for i := 1; i < len(ext); i++ {
		c := ext[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func summarizeTitle(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if nl := strings.IndexAny(text, "\r\n"); nl >= 0 {
		text = strings.TrimSpace(text[:nl])
	}
	runes := []rune(text)
	if len(runes) > 60 {
		return string(runes[:60]) + "..."
	}
	return text
}
