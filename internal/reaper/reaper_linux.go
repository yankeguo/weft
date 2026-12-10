//go:build linux

package reaper

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

// RunIfPID1 checks whether the current process is running as PID 1 (container
// main process / init). When true, it self-reexecs weft as a normal child PID,
// forwards container signals to that child, and reaps all orphaned zombie
// processes reparented to PID 1 without racing against Go's os/exec.Cmd.Wait.
//
// Returns (exitCode, true) when PID 1 supervision ran and the caller should
// immediately os.Exit(exitCode), or (0, false) for normal non-PID-1 execution.
func RunIfPID1() (int, bool) {
	if os.Getpid() != 1 {
		return 0, false
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		if len(os.Args) > 0 && os.Args[0] != "" {
			exe = os.Args[0]
		} else {
			exe = "/proc/self/exe"
		}
	}
	return runInit(exe, os.Args), true
}

func runInit(exe string, args []string) int {
	if len(args) == 0 {
		args = []string{exe}
	}

	// Register signal handlers BEFORE spawning the child so no SIGCHLD or
	// termination signal can ever be missed.
	sigCh := make(chan os.Signal, 32)
	signal.Notify(
		sigCh,
		syscall.SIGCHLD,
		syscall.SIGTERM,
		syscall.SIGINT,
		syscall.SIGHUP,
		syscall.SIGQUIT,
		syscall.SIGUSR1,
		syscall.SIGUSR2,
		syscall.SIGWINCH,
	)
	defer signal.Stop(sigCh)

	useForeground := hasControllingTTY(os.Stdin.Fd())
	proc, err := startChild(exe, args, useForeground)
	if err != nil {
		fmt.Fprintf(os.Stderr, "weft: init supervisor failed to spawn child: %v\n", err)
		return 1
	}
	childPID := proc.Pid

	// Run one immediate non-blocking reap pass in case the child exited before
	// we entered the event loop.
	if code, exited := reapChildren(childPID); exited {
		return code
	}

	for sig := range sigCh {
		if sig == syscall.SIGCHLD {
			if code, exited := reapChildren(childPID); exited {
				return code
			}
			continue
		}
		if s, ok := sig.(syscall.Signal); ok {
			_ = syscall.Kill(childPID, s)
		}
	}
	return 0
}

func startChild(exe string, args []string, useForeground bool) (*os.Process, error) {
	files := []*os.File{os.Stdin, os.Stdout, os.Stderr}
	if useForeground {
		proc, err := os.StartProcess(exe, args, &os.ProcAttr{
			Files: files,
			Sys: &syscall.SysProcAttr{
				Setpgid:    true,
				Foreground: true,
				Ctty:       int(os.Stdin.Fd()),
			},
		})
		if err == nil {
			return proc, nil
		}
		// Fall back cleanly if the container TTY does not allow TIOCSPGRP.
	}
	return os.StartProcess(exe, args, &os.ProcAttr{
		Files: files,
		Sys: &syscall.SysProcAttr{
			Setpgid: true,
		},
	})
}

func hasControllingTTY(fd uintptr) bool {
	var pgrp int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCGPGRP, uintptr(unsafe.Pointer(&pgrp)))
	return errno == 0 && pgrp > 0
}

// reapChildren drains all currently exited child processes via non-blocking
// Wait4(-1, WNOHANG). Orphaned zombie processes are silently reaped; if the
// supervised childPID has exited, its POSIX exit code is returned after
// draining any remaining ready zombies.
func reapChildren(childPID int) (exitCode int, childExited bool) {
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if pid > 0 {
			if pid == childPID {
				exitCode = waitStatusExitCode(ws)
				childExited = true
			}
			continue
		}
		// pid == 0 (no more ready children) or ECHILD (no children left).
		return exitCode, childExited
	}
}

func waitStatusExitCode(ws syscall.WaitStatus) int {
	if ws.Exited() {
		return ws.ExitStatus()
	}
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return 1
}
