//go:build !linux

package sandbox

import (
	"os/exec"
	"syscall"
)

// ConfigureCmd configures process-group cleanup and allowlisted environment variables
// for sandboxed bash execution on non-Linux Unix systems.
func ConfigureCmd(cmd *exec.Cmd, iso *UserIsolation, workDir string) {
	cmd.Dir = workDir
	cmd.Env = BuildBashEnv(iso, workDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
