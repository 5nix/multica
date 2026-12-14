//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package teamgithub

import (
	"os"
	"syscall"
)

func lock(f *os.File) bool { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil }
func owned(i os.FileInfo) bool {
	stat, ok := i.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && (i.IsDir() || stat.Nlink == 1)
}
