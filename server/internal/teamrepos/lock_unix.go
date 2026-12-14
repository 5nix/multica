//go:build darwin || linux

package teamrepos

import (
	"errors"
	"os"
	"syscall"
)

const marker = "policies.flock"

func owned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && (info.IsDir() || stat.Nlink == 1)
}

// The directory lock survives snapshot replacement and is released on exit.
// A hard link excludes legacy O_EXCL writers without an ambiguous interval
// between creating their sentinel and marking it as ours.
func acquireLock(root *os.Root, dir *os.File) error {
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return os.ErrExist
		}
		return err
	}
	info, err := root.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		file, createErr := root.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if createErr != nil {
			return createErr
		}
		if err := file.Close(); err != nil {
			return err
		}
		info, err = root.Lstat(marker)
	}
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() != 0 || int(stat.Uid) != os.Geteuid() {
		return errInvalidState
	}
	switch stat.Nlink {
	case 1:
		return root.Link(marker, lockName)
	case 2:
		lock, err := root.Lstat(lockName)
		if err == nil && os.SameFile(info, lock) {
			return nil
		}
	}
	return errInvalidState
}

// Never unlink a legacy writer's replacement sentinel.
func releaseLock(root *os.Root) error {
	info, err := root.Lstat(marker)
	if err != nil {
		return err
	}
	lock, err := root.Lstat(lockName)
	if err != nil {
		return err
	}
	if !os.SameFile(info, lock) {
		return errInvalidState
	}
	return root.Remove(lockName)
}
