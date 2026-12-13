//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package teamfiles

import (
	"os"
	"syscall"
)

func lockDirectory(dir *os.File) bool {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}
