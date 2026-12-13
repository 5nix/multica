//go:build !darwin && !linux

package teamrepos

import "os"

func owned(os.FileInfo) bool { return true }

func acquireLock(root *os.Root, _ *os.File) error {
	lock, err := root.OpenFile(lockName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err := lock.Close(); err != nil {
		root.Remove(lockName)
		return err
	}
	return nil
}

func releaseLock(root *os.Root) error { return root.Remove(lockName) }
