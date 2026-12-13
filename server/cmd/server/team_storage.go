package main

import (
	"os"
	"path/filepath"
	"strings"
)

// teamStorageSeparated checks the configured paths before either store creates
// directories. The operator must keep their parents stable after this check.
func teamStorageSeparated(dir, uploads, other string) bool {
	if !filepath.IsAbs(dir) || (other != "" && !filepath.IsAbs(other)) {
		return false
	}
	if uploads == "" {
		uploads = "./data/uploads"
	}
	root, ok := teamStoragePath(dir)
	if !ok {
		return false
	}
	for _, path := range []string{uploads, other} {
		if path == "" {
			continue
		}
		peer, ok := teamStoragePath(path)
		if !ok || teamPathsOverlap(root, peer) {
			return false
		}
		// Also reject lexical nesting through a link that points outside a store.
		abs, err := filepath.Abs(path)
		if err != nil || teamPathsOverlap(filepath.Clean(dir), abs) {
			return false
		}
	}
	return true
}

// Resolve the longest existing prefix. Lstat distinguishes missing components
// from dangling links, which must fail resolution.
func teamStoragePath(path string) (string, bool) {
	// Abs cleans ".." before resolving links, which can change its meaning.
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." || strings.ContainsRune(part, 0) {
			return "", false
		}
	}
	prefix, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	var suffix string
	for {
		_, err := os.Lstat(prefix)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(prefix)
			if err != nil {
				return "", false
			}
			info, err := os.Stat(resolved)
			if err != nil || !info.IsDir() {
				return "", false
			}
			return filepath.Join(resolved, suffix), true
		}
		parent := filepath.Dir(prefix)
		if !os.IsNotExist(err) || parent == prefix {
			return "", false
		}
		suffix = filepath.Join(filepath.Base(prefix), suffix)
		prefix = parent
	}
}

// Compare whole components, folding case even for directories that do not
// exist yet on a case-insensitive volume.
func teamPathsOverlap(a, b string) bool {
	left := strings.Split(strings.TrimSuffix(filepath.ToSlash(a), "/"), "/")
	right := strings.Split(strings.TrimSuffix(filepath.ToSlash(b), "/"), "/")
	for i := range min(len(left), len(right)) {
		if !strings.EqualFold(left[i], right[i]) {
			return false
		}
	}
	return true
}
