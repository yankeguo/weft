package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"unicode/utf8"

	"github.com/yankeguo/weft/internal/config"
)

type skillRoot struct {
	name    string
	dirAbs  string
	dirEval string
	root    *os.Root
}

// FS provides kernel-confined filesystem access backed by Go's os.Root:
//   - User workspace directory: read + write (confined against .. and symlink escapes)
//   - Permitted skill directories: read-only (confined against .. and symlink escapes)
//   - Everything else on the filesystem: denied
//
// When Cred.Active is true (Linux multi-UID isolation), files and directories created
// through FS are atomically chowned to Cred.UID:Cred.GID so the user's bash processes
// can freely read, modify, and delete them.
type FS struct {
	workDir     string
	workDirEval string
	workRoot    *os.Root
	skills      []skillRoot
	cred        Credential
	closed      atomic.Bool
}

// OpenFS opens confined os.Root handles for workDir and all permitted on-disk skills.
func OpenFS(workDir string, skills map[string]*config.SkillConfig, cred Credential) (*FS, error) {
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace dir: %w", err)
	}
	evalWork := absWork
	if ev, err := filepath.EvalSymlinks(absWork); err == nil {
		evalWork = ev
	}

	wRoot, err := os.OpenRoot(absWork)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %s: %w", absWork, err)
	}

	s := &FS{
		workDir:     absWork,
		workDirEval: evalWork,
		workRoot:    wRoot,
		cred:        cred,
	}

	if len(skills) > 0 {
		names := make([]string, 0, len(skills))
		for name := range skills {
			names = append(names, name)
		}
		slices.Sort(names)

		for _, name := range names {
			sk := skills[name]
			if sk == nil || sk.BaseDir == "" || sk.BaseDir == "(embedded)" {
				continue
			}
			absSkill, err := filepath.Abs(sk.BaseDir)
			if err != nil {
				continue
			}
			sRoot, err := os.OpenRoot(absSkill)
			if err != nil {
				continue
			}
			evalSkill := absSkill
			if ev, err := filepath.EvalSymlinks(absSkill); err == nil {
				evalSkill = ev
			}
			s.skills = append(s.skills, skillRoot{
				name:    name,
				dirAbs:  absSkill,
				dirEval: evalSkill,
				root:    sRoot,
			})
		}
	}

	return s, nil
}

// Close releases all underlying os.Root directory descriptors.
func (s *FS) Close() error {
	if s == nil || !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	var firstErr error
	if s.workRoot != nil {
		if err := s.workRoot.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for i := range s.skills {
		if s.skills[i].root != nil {
			if err := s.skills[i].root.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// WorkDir returns the canonical workspace directory path.
func (s *FS) WorkDir() string {
	return s.workDir
}

type resolvedTarget struct {
	root        *os.Root
	rel         string // Clean OS-separator relative path inside root ("." for root itself)
	rootDir     string // Base directory path on host
	isWorkspace bool
}

func (s *FS) resolve(op, rawPath string) (resolvedTarget, error) {
	if s == nil || s.closed.Load() || s.workRoot == nil {
		return resolvedTarget{}, os.ErrClosed
	}
	p := strings.TrimSpace(rawPath)
	if p == "" || p == "." {
		return resolvedTarget{
			root:        s.workRoot,
			rel:         ".",
			rootDir:     s.workDir,
			isWorkspace: true,
		}, nil
	}

	if !filepath.IsAbs(p) {
		cleaned := filepath.Clean(p)
		if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			return resolvedTarget{}, fmt.Errorf("access denied: path %q escapes user workspace", rawPath)
		}
		return resolvedTarget{
			root:        s.workRoot,
			rel:         cleaned,
			rootDir:     s.workDir,
			isWorkspace: true,
		}, nil
	}

	cleaned := filepath.Clean(p)
	if rel, ok := relWithin(s.workDir, cleaned); ok {
		return resolvedTarget{
			root:        s.workRoot,
			rel:         rel,
			rootDir:     s.workDir,
			isWorkspace: true,
		}, nil
	}
	if s.workDirEval != s.workDir {
		if rel, ok := relWithin(s.workDirEval, cleaned); ok {
			return resolvedTarget{
				root:        s.workRoot,
				rel:         rel,
				rootDir:     s.workDir,
				isWorkspace: true,
			}, nil
		}
	}

	for _, sk := range s.skills {
		if rel, ok := relWithin(sk.dirAbs, cleaned); ok {
			if op != "read" {
				return resolvedTarget{}, fmt.Errorf("access denied: cannot %s inside read-only skill %q", op, sk.name)
			}
			return resolvedTarget{
				root:        sk.root,
				rel:         rel,
				rootDir:     sk.dirAbs,
				isWorkspace: false,
			}, nil
		}
		if sk.dirEval != sk.dirAbs {
			if rel, ok := relWithin(sk.dirEval, cleaned); ok {
				if op != "read" {
					return resolvedTarget{}, fmt.Errorf("access denied: cannot %s inside read-only skill %q", op, sk.name)
				}
				return resolvedTarget{
					root:        sk.root,
					rel:         rel,
					rootDir:     sk.dirAbs,
					isWorkspace: false,
				}, nil
			}
		}
	}

	return resolvedTarget{}, fmt.Errorf("access denied: path %q is outside user workspace", rawPath)
}

func relWithin(base, target string) (string, bool) {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// Stat stats a path within the allowed roots (enforcing os.Root symlink confinement).
func (s *FS) Stat(op, rawPath string) (fs.FileInfo, error) {
	t, err := s.resolve(op, rawPath)
	if err != nil {
		return nil, err
	}
	return t.root.Stat(t.rel)
}

// ReadDir lists directory entries via os.Root (non-blocking open prevents FIFO deadlocks).
func (s *FS) ReadDir(rawPath string) ([]os.DirEntry, error) {
	t, err := s.resolve("read", rawPath)
	if err != nil {
		return nil, err
	}
	f, err := t.root.OpenFile(t.rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", rawPath)
	}
	return f.ReadDir(-1)
}

// OpenRead opens a regular file read-only via os.Root (rejecting symlinks that escape
// the root and non-regular files such as FIFOs/sockets without blocking).
func (s *FS) OpenRead(rawPath string) (*os.File, string, error) {
	t, err := s.resolve("read", rawPath)
	if err != nil {
		return nil, "", err
	}
	f, err := openRegularConfined(t.root, t.rel, rawPath)
	if err != nil {
		return nil, "", err
	}
	display := filepath.ToSlash(t.rel)
	if !t.isWorkspace {
		display = filepath.ToSlash(filepath.Join(t.rootDir, t.rel))
	}
	return f, display, nil
}

// ReadFile reads a confined regular file up to maxBytes (0 = unlimited).
func (s *FS) ReadFile(rawPath string, maxBytes int64) ([]byte, error) {
	t, err := s.resolve("read", rawPath)
	if err != nil {
		return nil, err
	}
	f, err := openRegularConfined(t.root, t.rel, rawPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds max size of %d bytes", maxBytes)
	}
	if maxBytes > 0 {
		data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("file exceeds max size of %d bytes", maxBytes)
		}
		return data, nil
	}
	return io.ReadAll(f)
}

func openRegularConfined(root *os.Root, rel, rawPath string) (*os.File, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, fmt.Errorf("%s is a directory", rawPath)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s is not a regular file", rawPath)
	}
	return f, nil
}

// WriteFileAtomic atomically writes data into the user's workspace using os.Root.
// Newly created parent directories and the temp file are chowned to the user's UID/GID
// via safe FD/Lchown calls so the user's bash processes own the resulting file.
func (s *FS) WriteFileAtomic(rawPath string, data []byte, perm os.FileMode) error {
	t, err := s.resolve("write", rawPath)
	if err != nil {
		return err
	}
	if t.rel == "." {
		return fmt.Errorf("cannot overwrite workspace root directory")
	}
	if perm == 0 {
		perm = 0o644
	}
	perm &= 0o777
	if s.cred.Active {
		// Restrictive default permission in multi-UID mode (owner rw, optional owner x).
		perm &= 0o700
		if perm == 0 {
			perm = 0o600
		}
	}

	parentRel := filepath.Dir(t.rel)
	if parentRel != "." && parentRel != "" {
		if err := s.mkdirAllOwned(t.root, parentRel); err != nil {
			return err
		}
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpName := ".weft-write-" + hex.EncodeToString(rnd[:])
	tmpRel := tmpName
	if parentRel != "." && parentRel != "" {
		tmpRel = filepath.Join(parentRel, tmpName)
	}

	f, err := t.root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = t.root.Remove(tmpRel)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if s.cred.Active {
		if err := f.Chown(int(s.cred.UID), int(s.cred.GID)); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := t.root.Rename(tmpRel, t.rel); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// WriteInboundFile safely writes an inbound channel attachment into workspace/<subdir>/
// using os.OpenRoot confinement, sanitizing the filename to a single path component and
// atomically reserving a unique filename via O_CREATE|O_EXCL (falling back to numeric
// and then random hex suffixes so concurrent uploads never overwrite each other).
// Returns the workspace-relative slash path (e.g. "inbox/report.pdf" or "inbox/report-2.pdf").
func (s *FS) WriteInboundFile(subdir, filename string, data []byte) (string, error) {
	cleanSub := strings.Trim(path.Clean(strings.ReplaceAll(strings.TrimSpace(subdir), "\\", "/")), "/")
	if cleanSub == "" || cleanSub == "." || strings.HasPrefix(cleanSub, "..") || strings.Contains(cleanSub, "/../") {
		cleanSub = "inbox"
	}
	base := sanitizeInboundFilename(filename)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		stem = "file"
	}

	rel := path.Join(cleanSub, base)
	err := s.writeFileExclusive(filepath.FromSlash(rel), data, 0o644)
	if err == nil {
		return rel, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return "", err
	}

	for i := 2; i <= 1000; i++ {
		rel = path.Join(cleanSub, fmt.Sprintf("%s-%d%s", stem, i, ext))
		err = s.writeFileExclusive(filepath.FromSlash(rel), data, 0o644)
		if err == nil {
			return rel, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}

	for range 16 {
		var rnd [4]byte
		if _, rerr := rand.Read(rnd[:]); rerr != nil {
			return "", rerr
		}
		rel = path.Join(cleanSub, fmt.Sprintf("%s-%s%s", stem, hex.EncodeToString(rnd[:]), ext))
		err = s.writeFileExclusive(filepath.FromSlash(rel), data, 0o644)
		if err == nil {
			return rel, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("failed to allocate unique inbound filename for %q", base)
}

func (s *FS) writeFileExclusive(rawPath string, data []byte, perm os.FileMode) error {
	t, err := s.resolve("write", rawPath)
	if err != nil {
		return err
	}
	if t.rel == "." {
		return fmt.Errorf("cannot overwrite workspace root directory")
	}
	if perm == 0 {
		perm = 0o644
	}
	perm &= 0o777
	if s.cred.Active {
		perm &= 0o700
		if perm == 0 {
			perm = 0o600
		}
	}

	parentRel := filepath.Dir(t.rel)
	if parentRel != "." && parentRel != "" {
		if err := s.mkdirAllOwned(t.root, parentRel); err != nil {
			return err
		}
	}

	f, err := t.root.OpenFile(t.rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = t.root.Remove(t.rel)
		}
	}()

	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if s.cred.Active {
		if err := f.Chown(int(s.cred.UID), int(s.cred.GID)); err != nil {
			_ = f.Close()
			return err
		}
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func sanitizeInboundFilename(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	s = path.Base(s)
	if s == "" || s == "." || s == ".." || s == "/" {
		return "attachment.bin"
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == 0 {
			sb.WriteByte('_')
			continue
		}
		sb.WriteRune(r)
	}
	out := sb.String()
	for {
		next := strings.TrimSpace(out)
		next = strings.TrimLeft(next, ".")
		next = strings.TrimSpace(next)
		if next == out {
			break
		}
		out = next
	}
	if out == "" {
		return "attachment.bin"
	}
	const maxBytes = 180
	if len(out) > maxBytes {
		ext := path.Ext(out)
		if len(ext) > 20 || !utf8.ValidString(ext) {
			ext = ""
		}
		stem := strings.TrimSuffix(out, ext)
		budget := maxBytes - len(ext)
		if budget <= 0 {
			ext = ""
			budget = maxBytes
		}
		truncated := truncateUTF8Bytes(stem, budget)
		if truncated == "" {
			truncated = "file"
		}
		out = truncated + ext
	}
	return out
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		end = i
	}
	return s[:end]
}

func (s *FS) mkdirAllOwned(root *os.Root, relDir string) error {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(relDir)), "/")
	cur := ""
	dirPerm := os.FileMode(0o755)
	if s.cred.Active {
		dirPerm = 0o700
	}
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		if info, err := root.Lstat(cur); err == nil {
			if !info.IsDir() {
				// If it's a symlink, let os.Root.Stat validate whether it stays inside root.
				if st, sErr := root.Stat(cur); sErr != nil {
					return sErr
				} else if !st.IsDir() {
					return fmt.Errorf("%s exists and is not a directory", cur)
				}
			}
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := root.Mkdir(cur, dirPerm); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			continue
		}
		if s.cred.Active {
			if err := root.Lchown(cur, int(s.cred.UID), int(s.cred.GID)); err != nil {
				return err
			}
		}
	}
	return nil
}

// ResolveWorkDir validates that rawPath refers to an existing directory strictly inside
// the user's workspace (without escaping via .. or symlinks) and returns its host path
// for use as exec.Cmd.Dir.
func (s *FS) ResolveWorkDir(rawPath string) (string, error) {
	t, err := s.resolve("exec", rawPath)
	if err != nil {
		return "", err
	}
	info, err := t.root.Stat(t.rel)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", rawPath)
	}
	if t.rel == "." {
		return s.workDir, nil
	}
	return filepath.Join(s.workDir, t.rel), nil
}

// Walk traverses a directory inside the allowed roots using root.FS() so neither
// traversal nor opened files can escape the root via symlinks.
func (s *FS) Walk(rawPath string, fn func(relSlash string, d fs.DirEntry, open func() (*os.File, error)) error) error {
	t, err := s.resolve("read", rawPath)
	if err != nil {
		return err
	}
	start := filepath.ToSlash(t.rel)
	if start == "" {
		start = "."
	}

	rootFS := t.root.FS()
	return fs.WalkDir(rootFS, start, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if p == start {
			return nil
		}

		// Filter out symlinks that escape the root or point to directories/non-regular files,
		// as well as special non-regular files (FIFOs, sockets, device nodes).
		if d.Type()&fs.ModeSymlink != 0 {
			st, err := t.root.Stat(filepath.FromSlash(p))
			if err != nil || st.IsDir() || !st.Mode().IsRegular() {
				return nil
			}
		} else if !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}

		relSlash := p
		if start != "." {
			relSlash = strings.TrimPrefix(p, start+"/")
		}
		relSlash = path.Clean(relSlash)

		openFn := func() (*os.File, error) {
			return openRegularConfined(t.root, filepath.FromSlash(p), relSlash)
		}
		return fn(relSlash, d, openFn)
	})
}
