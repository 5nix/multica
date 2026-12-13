//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !dragonfly

package teamgithub

import "os"

func lock(*os.File) bool     { return false }
func owned(os.FileInfo) bool { return false }
