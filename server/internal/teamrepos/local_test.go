package teamrepos

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func openLocal(t *testing.T, dir string) *fixture {
	t.Helper()
	f := setup()
	s, err := NewLocal(f, f, dir)
	want(t, err, nil)
	f.Service = s
	t.Cleanup(func() { want(t, s.Close(), nil) })
	return f
}

func TestLocalRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openLocal(t, dir)
	f.actor.Session = "synthetic-session"
	f.change(t, 0, Select, 3, 2)
	f.install.All = true
	f.change(t, 1, Enable)
	ctx, scope := t.Context(), f.install.Scope
	token, err := f.Begin(ctx, scope, 2, Disable, nil)
	want(t, err, nil)
	want(t, f.Close(), nil)
	path := filepath.Join(dir, stateName)
	raw, err := os.ReadFile(path)
	want(t, err, nil)
	if bytes.Contains(raw, []byte(token)) || bytes.Contains(raw, []byte(f.actor.Session)) {
		t.Fatal("stored transient authorization")
	}
	info, err := os.Stat(path)
	want(t, err, nil)
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal("unexpected policy permissions")
	}
	f = openLocal(t, dir)
	f.actor.Session = "synthetic-session"
	want(t, f.Finish(ctx, scope, token, true), ErrStale)
	_, err = f.Begin(ctx, scope, 1, Disable, nil)
	want(t, err, ErrStale)
	f.verify(t, 2, true, 2, 3)
	f.actor.User = "b"
	f.verify(t, 0, false)
	f.change(t, 0, Select, 3)
	f.actor.User = "a"
	f.actor.Workspace, f.install.Workspace = "other", "other"
	f.verify(t, 0, false)
	f.actor.Workspace, f.install.Workspace = "w", "w"
	f.actor.GitHubID, f.install.AccountID = 4, 4
	f.verify(t, 0, false)
	f.actor.GitHubID, f.install.AccountID = 1, 1
	f.install.InstallationID++
	f.verify(t, 0, false)
	want(t, f.Close(), nil)
	f = openLocal(t, dir)
	f.verify(t, 2, true, 2, 3)
	f.actor.User = "b"
	f.verify(t, 1, false, 3)
}

func TestLocalLiveSelection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openLocal(t, dir)
	f.change(t, 0, Select, 2, 3)
	delete(f.repos, 3)
	f.verify(t, 1, false, 2)
	f.install.All = true
	f.change(t, 1, Enable)
	f.verify(t, 2, true, 2)
	f.repoErr = context.DeadlineExceeded
	_, _, err := f.Settings(t.Context(), f.install.Scope)
	want(t, err, context.DeadlineExceeded)
	want(t, f.Close(), nil)
	f = openLocal(t, dir)
	f.verify(t, 2, true, 2, 3)
	delete(f.repos, 2)
	f.change(t, 2, Disable)
	f.add(2)
	f.verify(t, 3, false, 3)
	want(t, f.Close(), nil)
	openLocal(t, dir).verify(t, 3, false, 3)
}

func TestLocalExclusiveAndAtomic(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openLocal(t, dir)
	if _, err := NewLocal(f, f, dir); !errors.Is(err, os.ErrExist) {
		t.Fatalf("unexpected lock result %v", err)
	}
	f.change(t, 0, Select, 2)
	ctx, scope := t.Context(), f.install.Scope
	token, err := f.Begin(ctx, scope, 1, Select, []int64{3})
	want(t, err, nil)
	block := filepath.Join(dir, tempName)
	want(t, os.Mkdir(block, 0700), nil)
	if f.Finish(ctx, scope, token, true) == nil {
		t.Fatal("accepted failed write")
	}
	f.verify(t, 1, false, 2)
	want(t, os.Remove(block), nil)
	want(t, f.Finish(ctx, scope, token, true), ErrStale)
	pending, err := f.Begin(ctx, scope, 1, Select, nil)
	want(t, err, nil)
	want(t, f.Close(), nil)
	g := openLocal(t, dir)
	g.verify(t, 1, false, 2)
	want(t, f.Finish(ctx, scope, pending, true), ErrStale)
	want(t, f.Close(), nil)
	if _, err := NewLocal(f, f, dir); !errors.Is(err, os.ErrExist) {
		t.Fatal("second close released another owner's lock")
	}
}

func TestLocalRejectsCorruption(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openLocal(t, dir)
	f.change(t, 0, Select, 2)
	want(t, f.Close(), nil)
	path := filepath.Join(dir, stateName)
	raw, err := os.ReadFile(path)
	want(t, err, nil)
	for _, bad := range [][]byte{nil, []byte("{}"), raw[:len(raw)/2], bytes.Replace(raw, []byte("[2]"), []byte("[3]"), 1)} {
		want(t, os.WriteFile(path, bad, 0600), nil)
		_, err = NewLocal(f, f, dir)
		want(t, err, errInvalidState)
	}
	want(t, os.WriteFile(path, raw, 0600), nil)
	openLocal(t, dir).verify(t, 1, false, 2)
}

func TestLocalUncommittedFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openLocal(t, dir)
	f.change(t, 0, Select, 2)
	want(t, f.Close(), nil)
	want(t, os.WriteFile(filepath.Join(dir, tempName), []byte("partial"), 0600), nil)
	f = openLocal(t, dir)
	f.verify(t, 1, false, 2)
	f.change(t, 1, Select, 3)
	f.verify(t, 2, false, 3)
}

func TestLocalPrivateStorage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	dir := filepath.Join(t.TempDir(), "private")
	f := openLocal(t, dir)
	f.change(t, 0, Select, 2)
	want(t, f.Close(), nil)
	want(t, os.Chmod(dir, 0755), nil)
	if _, err := NewLocal(f, f, dir); err == nil {
		t.Fatal("accepted public directory")
	}
	want(t, os.Chmod(dir, 0700), nil)
	want(t, os.Chmod(filepath.Join(dir, stateName), 0644), nil)
	_, err := NewLocal(f, f, dir)
	want(t, err, errInvalidState)
}
