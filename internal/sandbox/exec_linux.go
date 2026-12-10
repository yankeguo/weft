//go:build linux

package sandbox

import (
	"os/exec"
	"syscall"
)

// ConfigureCmd configures process-group cleanup, allowlisted environment variables,
// and (when Linux multi-UID isolation is active) kernel-enforced non-root UID/GID
// credentials with cleared supplementary groups.
func ConfigureCmd(cmd *exec.Cmd, iso *UserIsolation, workDir string) {
	cmd.Dir = workDir
	cmd.Env = BuildBashEnv(iso, workDir)
	applyLinuxProcAttr(cmd, iso)
}

// ConfigureMCPCmd configures a stdio MCP subprocess with process-group cleanup,
// safe sandbox base env + server-specific extraEnv (without WEFT_BASH_ENV_PASS
// or unscoped user env), and Linux multi-UID credentials when active.
func ConfigureMCPCmd(cmd *exec.Cmd, iso *UserIsolation, extraEnv map[string]string) {
	workDir := cmd.Dir
	if workDir == "" && iso != nil {
		workDir = iso.WorkDir
	}
	cmd.Dir = workDir
	cmd.Env = buildMCPEnvForWorkDir(iso, workDir, extraEnv)
	applyLinuxProcAttr(cmd, iso)
}

func applyLinuxProcAttr(cmd *exec.Cmd, iso *UserIsolation) {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if iso != nil && iso.Active && iso.Cred.Active {
		attr.Credential = &syscall.Credential{
			Uid:    iso.Cred.UID,
			Gid:    iso.Cred.GID,
			Groups: []uint32{},
		}
	}
	cmd.SysProcAttr = attr
}
