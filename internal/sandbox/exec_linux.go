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
	attr := &syscall.SysProcAttr{Setpgid: true}
	if iso != nil {
		cmd.Env = BuildBashEnv(iso, workDir)
		if iso.Active && iso.Cred.Active {
			attr.Credential = &syscall.Credential{
				Uid:    iso.Cred.UID,
				Gid:    iso.Cred.GID,
				Groups: []uint32{},
			}
		}
	}
	cmd.SysProcAttr = attr
}
