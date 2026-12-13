package teamexec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// dyld needs the root directory itself, not its descendants.
// The Go runtime queries the system page size during startup.
const isolatedProfile = `
(version 1)
(deny default)
(allow file-read-data (literal "/"))
(allow sysctl-read (sysctl-name "hw.pagesize_compat") (sysctl-name "hw.pagesize"))
(allow process-exec (literal (param "PROGRAM")))
`

// isolatedCommand is only for a fixed, trusted synthetic binary and fixed
// arguments. Its path must remain under trusted control through Start.
// The caller supplies pipes only, never inherited files or extra descriptors.
func isolatedCommand(ctx context.Context, executable string, args ...string) (*exec.Cmd, error) {
	if !filepath.IsAbs(executable) {
		return nil, os.ErrInvalid
	}
	program, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(program)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil, os.ErrInvalid
	}
	sandboxArgs := []string{"-D", "PROGRAM=" + program, "-p", isolatedProfile, program}
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append(sandboxArgs, args...)...)
	cmd.Dir = "/"
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, nil
}
