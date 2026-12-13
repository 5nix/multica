//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !dragonfly

package teamfiles

import "os"

// Fail closed where exclusive directory locking is unavailable.
func lockDirectory(*os.File) bool { return false }
