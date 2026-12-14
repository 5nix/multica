//go:build darwin || linux

package teamexec

import (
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
	if len(q.Name) > 255 || len(q.Data) > maxToolBytes {
		return "", denied
	}
	if q.Op == "save_handoff" {
		return "", a.saveHandoff(q)
	}
	var result string
	err := a.broker.locked(func() error {
		r := a.issued
		current, err := a.broker.load(r.Binding)
		if err != nil || current.claim() != r || current.Status != "active" {
			return denied
		}
		if q.Op == "read_handoff" {
			result, err = current.readHandoff(q)
			return err
		}
		scope := r.scope(q.Op)
		if scope == "" || !fs.ValidPath(q.Name) || q.Name == "." || strings.ContainsAny(q.Name, "/\\\x00") {
			return denied
		}
		var pkg string
		if q.Op == "install" || q.Op == "dependency" {
			pkg = a.broker.packages[packageKey{r.Binding.Base, q.Name}]
			if q.Data != "" || len(pkg) == 0 || len(pkg) > maxToolBytes {
				return denied
			}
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
		if err := syncDir(root); err != nil {
			return err
		}
		write := false
		switch q.Op {
		case "install":
			write = true
			q.Data = pkg
		case "write":
			write = true
		case "cache", "history", "log":
			write = q.Data != ""
		}
		if !write {
			buf, err := readBounded(dir, q.Name, maxToolBytes)
			if err != nil {
				return err
			}
			if q.Op == "dependency" && string(buf) != pkg {
				return denied
			}
			result = string(buf)
			return nil
		}
		if info, err := dir.Lstat(q.Name); err == nil {
			if !regular(info) || info.Size() > maxToolBytes {
				return denied
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Stage outside the tool namespace, including on case-folding volumes.
		if err := publish(root, scope+"/"+q.Name, toolStage, []byte(q.Data)); err != nil {
			return err
		}
		return errors.Join(syncDir(dir), syncDir(root))
	})
	if errors.Is(err, fs.ErrNotExist) {
		return "", fs.ErrNotExist
	}
	if err != nil {
		return "", denied
	}
	return result, nil
}

const (
	maxToolBytes = 1 << 20
	toolStage    = ".multica-stage"
)

func syncDir(dir *os.Root) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func regular(info fs.FileInfo) bool {
	return info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1
}

// Root can resolve in-root symlinks even with O_NOFOLLOW. Check both
// the directory entry and the descriptor before reading any bytes.
func readBounded(dir *os.Root, name string, limit int64) ([]byte, error) {
	entry, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !regular(entry) || entry.Size() > limit {
		return nil, denied
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !regular(info) || !os.SameFile(entry, info) {
		return nil, denied
	}
	buf, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(buf)) != info.Size() || int64(len(buf)) > limit {
		return nil, denied
	}
	return buf, nil
}

// Only the lock holder can own a stage. Never promote leftovers.
func discardStage(dir *os.Root, name string) error {
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || !regular(info) {
		return denied
	}
	return dir.Remove(name)
}

func replace(dir *os.Root, name, stage string, data []byte) error {
	if err := publish(dir, name, stage, data); err != nil {
		return err
	}
	return syncDir(dir)
}

func publish(dir *os.Root, name, stage string, data []byte) error {
	if err := discardStage(dir, stage); err != nil {
		return err
	}
	f, err := dir.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(stage)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return dir.Rename(stage, name)
}
