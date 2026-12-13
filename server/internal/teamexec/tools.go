//go:build darwin || linux

package teamexec

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

type request struct {
	Op, Name, Data string
}

func (r record) scope(op string) string {
	id := r.Binding
	switch op {
	case "install", "dependency":
		return "deps-" + key(id.Workspace, id.User, id.Base)
	case "read", "write":
		return "repo-" + key(id.Workspace, id.User, id.Repository, id.Task)
	case "cache", "history", "log":
		return op + "-" + key(id.Workspace, id.User, id.Repository, id.Task, r.Node.Provider, r.Node.Subscription)
	}
	return ""
}

// No tool exposes credentials,
// file descriptors, store paths, or a command interpreter.
func (a *attempt) tool(q request) (string, error) {
	var result string
	err := a.broker.locked(func() error {
		r := a.issued
		data, err := a.broker.root.ReadFile("task-" + key(r.Binding.Workspace, r.Binding.Task))
		var current record
		if err != nil || json.Unmarshal(data, &current) != nil || current != r || current.Status != "active" {
			return denied
		}
		scope := r.scope(q.Op)
		if scope == "" || !fs.ValidPath(q.Name) || q.Name == "." || strings.ContainsAny(q.Name, "/\\\x00") {
			return denied
		}
		root := a.broker.root
		if err := root.Mkdir(scope, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, err := root.Lstat(scope)
		if err != nil || !info.IsDir() {
			return denied
		}
		dir, err := root.OpenRoot(scope)
		if err != nil {
			return err
		}
		defer dir.Close()
		write := false
		switch q.Op {
		case "install":
			write = true
			q.Data = "synthetic dependency"
		case "write":
			write = true
		case "cache", "history", "log":
			write = q.Data != ""
		}
		result, err = file(dir, q.Name, q.Data, write)
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return "", fs.ErrNotExist
	}
	if err != nil {
		return "", denied
	}
	return result, nil
}

// The fake tools support single-component regular files only. Inspect the
// opened descriptor before reading or truncating, including hard-link count.
func file(dir *os.Root, name, data string, write bool) (string, error) {
	// Root may resolve an in-root symlink even with O_NOFOLLOW.
	if info, err := dir.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return "", denied
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	flags := os.O_RDONLY
	if write {
		flags = os.O_WRONLY | os.O_CREATE
	}
	f, err := dir.OpenFile(name, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return "", denied
	}
	if write {
		if err := f.Truncate(0); err != nil {
			return "", err
		}
		_, err = f.WriteString(data)
		return "", err
	}
	buf, err := io.ReadAll(f)
	return string(buf), err
}
