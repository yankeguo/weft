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

// ConfigureMCPCmd configures a stdio MCP subprocess with process-group cleanup
// and safe sandbox base env + server-specific extraEnv (without WEFT_BASH_ENV_PASS
// or unscoped user env) on non-Linux Unix systems.
func ConfigureMCPCmd(cmd *exec.Cmd, iso *UserIsolation, extraEnv map[string]string) {
	workDir := cmd.Dir
	if workDir == "" && iso != nil {
		workDir = iso.WorkDir
	}
	cmd.Dir = workDir
	cmd.Env = buildMCPEnvForWorkDir(iso, workDir, extraEnv)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
