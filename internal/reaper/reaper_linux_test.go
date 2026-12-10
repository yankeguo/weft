//go:build linux

package reaper

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const prSetChildSubreaper = 36

func TestRunInitExitCodePropagation(t *testing.T) {
	code := runInit("/bin/sh", []string{"/bin/sh", "-c", "exit 42"})
	if code != 42 {
		t.Fatalf("runInit exit code = %d, want 42", code)
	}
}

func TestRunInitReapsOrphanedZombies(t *testing.T) {
	if os.Getenv("GO_WANT_REAPER_SUBREAPER_HELPER") == "1" {
		// Become a child subreaper (same kernel reparenting behavior as PID 1,
		// works unprivileged on Linux >= 3.4).
		if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); errno != 0 {
			fmt.Fprintf(os.Stderr, "prctl(PR_SET_CHILD_SUBREAPER) failed: %v\n", errno)
			os.Exit(2)
		}

		markerFile := os.Getenv("REAPER_MARKER_FILE")
		subreaperPID := os.Getpid()
		// Spawn a child that double-forks 12 short-lived orphans (reparented to us!)
		// and verifies via /proc/*/stat that ZERO zombie processes remain under us.
		script := fmt.Sprintf(`
i=0
while [ "$i" -lt 12 ]; do
  ( ( exit 0 ) & )
  i=$((i + 1))
done
# Give the kernel and subreaper time to reparent and reap all 12 orphans.
sleep 0.3
zombies=0
for f in /proc/[0-9]*/stat; do
  [ -r "$f" ] || continue
  rest=$(cat "$f" 2>/dev/null | sed 's/.*) //')
  state=$(printf '%%s' "$rest" | awk '{print $1}')
  ppid=$(printf '%%s' "$rest" | awk '{print $2}')
  if [ "$state" = "Z" ] && [ "$ppid" = "%d" ]; then
    zombies=$((zombies + 1))
  fi
done
echo "zombies=$zombies" > %q
if [ "$zombies" -ne 0 ]; then
  exit 99
fi
exit 7
`, subreaperPID, markerFile)
		os.Exit(runInit("/bin/sh", []string{"/bin/sh", "-c", script}))
	}

	markerFile := filepath.Join(t.TempDir(), "marker.txt")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRunInitReapsOrphanedZombies$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_REAPER_SUBREAPER_HELPER=1",
		"REAPER_MARKER_FILE="+markerFile,
	)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err == nil {
		t.Fatalf("expected exit code 7, got 0 (out=%s)", string(out))
	}
	if !isExitCode(err, 7, &exitErr) {
		t.Fatalf("expected exit code 7, got err=%v out=%s", err, string(out))
	}
	data, err := os.ReadFile(markerFile)
	if err != nil || strings.TrimSpace(string(data)) != "zombies=0" {
		t.Fatalf("expected zombies=0, got data=%q err=%v", string(data), err)
	}
}

func TestRunInitForwardsSIGTERM(t *testing.T) {
	if os.Getenv("GO_WANT_REAPER_SIG_HELPER") == "1" {
		readyFile := os.Getenv("REAPER_READY_FILE")
		sigFile := os.Getenv("REAPER_SIG_FILE")
		script := fmt.Sprintf(`
trap 'echo GOT_TERM > %q; exit 19' TERM
echo READY > %q
sleep 10 &
wait $!
`, sigFile, readyFile)
		os.Exit(runInit("/bin/sh", []string{"/bin/sh", "-c", script}))
	}

	tmp := t.TempDir()
	readyFile := filepath.Join(tmp, "ready")
	sigFile := filepath.Join(tmp, "sig")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRunInitForwardsSIGTERM$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_REAPER_SIG_HELPER=1",
		"REAPER_READY_FILE="+readyFile,
		"REAPER_SIG_FILE="+sigFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}

	// Wait for child to install its TERM trap.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("child did not become ready in time")
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal SIGTERM: %v", err)
	}

	err = cmd.Wait()
	var exitErr *exec.ExitError
	if !isExitCode(err, 19, &exitErr) {
		t.Fatalf("expected forwarded SIGTERM trap exit code 19, got %v", err)
	}
	got, err := os.ReadFile(sigFile)
	if err != nil || strings.TrimSpace(string(got)) != "GOT_TERM" {
		t.Fatalf("expected GOT_TERM in sigFile, got %q err=%v", string(got), err)
	}
}

func isExitCode(err error, want int, dst **exec.ExitError) bool {
	if err == nil {
		return want == 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		if dst != nil {
			*dst = ee
		}
		return ee.ExitCode() == want
	}
	return false
}
