package teamexec

import (
	"context"
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const (
	sandbox = "/usr/bin/bwrap"
	limiter = "/usr/bin/prlimit"
)

// The host administrator owns the launcher chain. Do not resolve helpers
// through PATH or accept a setuid sandbox.
func trustedLauncher(path string) bool {
	for {
		info, err := os.Lstat(path)
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode()&(os.ModeSetuid|os.ModeSetgid|0022) != 0 {
			return false
		}
		if path == sandbox || path == limiter {
			if !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
				return false
			}
		} else if !info.IsDir() {
			return false
		}
		if path == "/" {
			return true
		}
		path = filepath.Dir(path)
	}
}

// Only a trusted fixture may supply the worker. Pin its descriptor through
// launch so that validation and the private, read-only copy use the same file.
func staticWorker(path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, denied
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, denied
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 || info.Mode()&(os.ModeSetuid|os.ModeSetgid|0022) != 0 || info.Size() > 32<<20 {
		f.Close()
		return nil, denied
	}
	owner := info.Sys().(*syscall.Stat_t).Uid
	if owner != 0 && owner != uint32(os.Geteuid()) {
		f.Close()
		return nil, denied
	}
	binary, err := elf.NewFile(f)
	if err != nil || binary.Type != elf.ET_EXEC {
		f.Close()
		return nil, denied
	}
	for _, p := range binary.Progs {
		if p.Type == elf.PT_INTERP || p.Type == elf.PT_DYNAMIC {
			f.Close()
			return nil, denied
		}
	}
	return f, nil
}

func isolatedCommand(ctx context.Context, executable string, args ...string) (*exec.Cmd, error) {
	if len(args) != 1 {
		return nil, denied
	}
	switch args[0] {
	case "prepare", "handoff", "peer", "resume", "hold", "fail", "silent", "trailing", "lost", "revoked",
		"resource-a", "resource-b", "resource-ab":
	default:
		return nil, denied
	}
	if !trustedLauncher(limiter) || !trustedLauncher(sandbox) {
		return nil, denied
	}
	worker, err := staticWorker(executable)
	if err != nil {
		return nil, err
	}
	// The worker is namespace init. Its exit tears down even descendants
	// which changed sessions before the supervisor can report success.
	cmd := exec.CommandContext(ctx, limiter,
		"--cpu=10:10", "--as=2147483648:2147483648", "--nofile=64:64",
		"--nproc=512:512", "--core=0:0", "--fsize=33554432:33554432", "--",
		sandbox, "--unshare-user", "--disable-userns", "--unshare-pid", "--as-pid-1",
		"--unshare-net", "--unshare-ipc", "--unshare-uts", "--new-session", "--die-with-parent",
		"--clearenv", "--cap-drop", "ALL", "--perms", "0555", "--ro-bind-data", "3", "/worker",
		"--remount-ro", "/", "--chdir", "/", "--", "/worker", args[0])
	cmd.Dir = "/"
	cmd.Env = []string{}
	cmd.ExtraFiles = []*os.File{worker}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, nil
}
