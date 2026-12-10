package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/sandbox"
)

const (
	maxStdioStderrBytes = 4096
	maxStdioFrameBytes  = 32 * 1024 * 1024
)

type stdioTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *tailRingBuffer

	writeMu  sync.Mutex
	nextID   atomic.Int64
	replySem chan struct{}

	pendingMu sync.Mutex
	pending   map[string]chan rpcResponsePayload
	closedErr error

	closed    atomic.Bool
	doneCh    chan struct{}
	closeOnce sync.Once
}

func newStdioTransport(cfg *config.MCPServerConfig, iso *sandbox.UserIsolation, workDir string) (*stdioTransport, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, fmt.Errorf("mcp server %q: stdio command is required", cfg.Name)
	}

	effectiveWorkDir := workDir
	if wd := strings.TrimSpace(cfg.WorkDir); wd != "" {
		if !filepath.IsAbs(wd) && workDir != "" {
			effectiveWorkDir = filepath.Join(workDir, wd)
		} else {
			effectiveWorkDir = wd
		}
	}

	commandPath := cfg.Command
	if customPath := cfg.Env["PATH"]; customPath != "" && !strings.ContainsRune(commandPath, os.PathSeparator) {
		if found := lookPathIn(commandPath, customPath); found != "" {
			commandPath = found
		}
	} else if !filepath.IsAbs(commandPath) && strings.ContainsRune(commandPath, os.PathSeparator) && effectiveWorkDir != "" {
		commandPath = filepath.Join(effectiveWorkDir, commandPath)
	}

	cmd := exec.Command(commandPath, cfg.Args...)
	sandbox.ConfigureCmd(cmd, iso, effectiveWorkDir)
	if len(cfg.Env) > 0 {
		cmd.Env = mergeEnvVars(cmd.Env, cfg.Env)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp server %q: stdin pipe: %w", cfg.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp server %q: stdout pipe: %w", cfg.Name, err)
	}
	stderrBuf := newTailRingBuffer(maxStdioStderrBytes)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp server %q: start %q: %w", cfg.Name, cfg.Command, err)
	}

	t := &stdioTransport{
		cmd:      cmd,
		stdin:    stdin,
		stderr:   stderrBuf,
		replySem: make(chan struct{}, 8),
		pending:  make(map[string]chan rpcResponsePayload),
		doneCh:   make(chan struct{}),
	}
	go t.readLoop(stdout)
	return t, nil
}

func lookPathIn(name, pathEnv string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

func (t *stdioTransport) Alive() bool {
	if t == nil || t.closed.Load() {
		return false
	}
	t.pendingMu.Lock()
	alive := t.closedErr == nil
	t.pendingMu.Unlock()
	return alive
}

func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		chunk, isPrefix, err := br.ReadLine()
		if len(chunk) > 0 {
			if buf.Len()+len(chunk) > maxBytes {
				return nil, fmt.Errorf("stdio MCP frame exceeds maximum size (%d bytes)", maxBytes)
			}
			buf.Write(chunk)
		}
		if err != nil {
			return buf.Bytes(), err
		}
		if !isPrefix {
			return buf.Bytes(), nil
		}
	}
}

func (t *stdioTransport) readLoop(stdout io.Reader) {
	defer close(t.doneCh)
	br := bufio.NewReaderSize(stdout, 64*1024)

	var readErr error
	for {
		line, err := readBoundedLine(br, maxStdioFrameBytes)
		if len(line) > 0 {
			t.handleLine(bytes.TrimSpace(line))
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}

	waitErr := t.cmd.Wait()
	finalErr := readErr
	if finalErr == nil {
		if waitErr != nil {
			finalErr = fmt.Errorf("stdio MCP process exited: %w", waitErr)
		} else {
			finalErr = errors.New("stdio MCP process closed stdout")
		}
	}
	if stderr := strings.TrimSpace(t.stderr.String()); stderr != "" {
		finalErr = fmt.Errorf("%w (stderr: %s)", finalErr, stderr)
	}

	t.pendingMu.Lock()
	t.closedErr = finalErr
	for k, ch := range t.pending {
		ch <- rpcResponsePayload{err: finalErr}
		delete(t.pending, k)
	}
	t.pendingMu.Unlock()
}

func (t *stdioTransport) sendAsyncFrame(payload []byte) {
	select {
	case t.replySem <- struct{}{}:
		go func() {
			defer func() { <-t.replySem }()
			_ = t.writeFrame(payload)
		}()
	default:
	}
}

func (t *stdioTransport) handleLine(line []byte) {
	if len(line) == 0 || line[0] != '{' {
		// Ignore blank lines or non-JSON log lines written to stdout by noisy servers.
		return
	}
	var msg rpcIncoming
	if err := json.Unmarshal(line, &msg); err != nil {
		return
	}

	// Respond asynchronously to server-initiated requests so readLoop can never deadlock on writeMu.
	if msg.Method != "" && len(msg.ID) > 0 && string(bytes.TrimSpace(msg.ID)) != "null" {
		if msg.Method == "ping" {
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  map[string]any{},
			}
			if b, err := json.Marshal(resp); err == nil {
				t.sendAsyncFrame(b)
			}
			return
		}
		errResp := map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"error": map[string]any{
				"code":    -32601,
				"message": fmt.Sprintf("method %q not supported by client", msg.Method),
			},
		}
		if b, err := json.Marshal(errResp); err == nil {
			t.sendAsyncFrame(b)
		}
		return
	}

	// Ignore notifications or messages without matching client ID.
	key, hasID := normalizeIDKey(msg.ID)
	if !hasID || msg.Method != "" {
		return
	}

	t.pendingMu.Lock()
	ch, ok := t.pending[key]
	if ok {
		delete(t.pending, key)
	}
	t.pendingMu.Unlock()

	if !ok {
		return
	}
	if msg.Error != nil {
		ch <- rpcResponsePayload{err: msg.Error}
		return
	}
	ch <- rpcResponsePayload{result: msg.Result}
}

func (t *stdioTransport) writeFrame(payload []byte) error {
	if t.closed.Load() {
		return errors.New("stdio MCP transport closed")
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.closed.Load() {
		return errors.New("stdio MCP transport closed")
	}
	if _, err := t.stdin.Write(append(payload, '\n')); err != nil {
		return err
	}
	return nil
}

func (t *stdioTransport) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	key := intIDKey(id)
	ch := make(chan rpcResponsePayload, 1)

	t.pendingMu.Lock()
	if t.closedErr != nil {
		err := t.closedErr
		t.pendingMu.Unlock()
		return nil, err
	}
	t.pending[key] = ch
	t.pendingMu.Unlock()

	reqBytes, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		t.removePending(key)
		return nil, err
	}
	if err := t.writeFrame(reqBytes); err != nil {
		t.removePending(key)
		if stderr := strings.TrimSpace(t.stderr.String()); stderr != "" {
			return nil, fmt.Errorf("write MCP request %s: %w (stderr: %s)", method, err, stderr)
		}
		return nil, fmt.Errorf("write MCP request %s: %w", method, err)
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-ctx.Done():
		t.removePending(key)
		// Best-effort MCP cancellation notification so the server can abort in-flight work.
		if cancelBytes, merr := json.Marshal(rpcNotification{
			JSONRPC: "2.0",
			Method:  "notifications/cancelled",
			Params: map[string]any{
				"requestId": id,
				"reason":    ctx.Err().Error(),
			},
		}); merr == nil {
			t.sendAsyncFrame(cancelBytes)
		}
		return nil, ctx.Err()
	}
}

func (t *stdioTransport) Notify(_ context.Context, method string, params any) error {
	payload, err := json.Marshal(rpcNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	return t.writeFrame(payload)
}

func (t *stdioTransport) removePending(key string) {
	t.pendingMu.Lock()
	delete(t.pending, key)
	t.pendingMu.Unlock()
}

func (t *stdioTransport) Close() error {
	t.closeOnce.Do(func() {
		t.closed.Store(true)
		// Close stdin WITHOUT holding writeMu so a blocked writer cannot deadlock Close().
		_ = t.stdin.Close()

		select {
		case <-t.doneCh:
			return
		case <-time.After(500 * time.Millisecond):
		}
		if t.cmd.Process != nil {
			// Graceful SIGTERM to the entire process group before escalating to SIGKILL.
			_ = syscall.Kill(-t.cmd.Process.Pid, syscall.SIGTERM)
		}
		select {
		case <-t.doneCh:
			return
		case <-time.After(1 * time.Second):
		}
		if t.cmd.Process != nil {
			_ = syscall.Kill(-t.cmd.Process.Pid, syscall.SIGKILL)
		}
		select {
		case <-t.doneCh:
		case <-time.After(1500 * time.Millisecond):
		}
	})
	return nil
}

func mergeEnvVars(base []string, extra map[string]string) []string {
	merged := make(map[string]string, len(base)+len(extra))
	order := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, exists := merged[k]; !exists {
			order = append(order, k)
		}
		merged[k] = v
	}
	extraKeys := make([]string, 0, len(extra))
	for k := range extra {
		extraKeys = append(extraKeys, k)
	}
	slices.Sort(extraKeys)
	for _, k := range extraKeys {
		if _, exists := merged[k]; !exists {
			order = append(order, k)
		}
		merged[k] = extra[k]
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+merged[k])
	}
	return out
}

type tailRingBuffer struct {
	mu   sync.Mutex
	max  int
	data []byte
}

func newTailRingBuffer(maxBytes int) *tailRingBuffer {
	return &tailRingBuffer{max: maxBytes}
}

func (b *tailRingBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	orig := len(p)
	if len(p) >= b.max {
		b.data = append(b.data[:0], p[len(p)-b.max:]...)
		return orig, nil
	}
	b.data = append(b.data, p...)
	if len(b.data) > b.max {
		b.data = append(b.data[:0], b.data[len(b.data)-b.max:]...)
	}
	return orig, nil
}

func (b *tailRingBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}
