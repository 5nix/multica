//go:build darwin || linux

package teamrepos

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLocalCrashRecovery(t *testing.T) {
	if dir := os.Getenv("TEAMREPOS_TEST_CHILD_DIR"); dir != "" {
		f := openWriter(t, dir)
		f.change(t, 0, Select, 2)
		want(t, dispatch(t, f), nil)
		f.binding.EffectID = "interrupted"
		f.github = writeHook{f, func() {
			want(t, os.WriteFile(filepath.Join(dir, tempName), []byte("{"), 0600), nil)
			_, err := os.Stdout.WriteString("ready")
			want(t, err, nil)
			_, err = io.Copy(io.Discard, os.Stdin)
			want(t, err, nil)
			os.Exit(23)
		}}
		t.Fatalf("unexpected dispatch return: %v", dispatch(t, f))
	}
	dir := filepath.Join(t.TempDir(), "private")
	runCrashWriter(t, dir)
	f := openWriter(t, dir)
	f.verify(t, 1, false, 2)
	want(t, dispatch(t, f), ErrDuplicate)
	f.binding.EffectID = "interrupted"
	want(t, dispatch(t, f), ErrUncertain)
	if f.writes.Load() != 0 {
		t.Fatal("replayed write after crash")
	}
	f.change(t, 1, Select, 3)
}

func runCrashWriter(t *testing.T, dir string) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestLocalCrashRecovery$")
	cmd.Env = append(os.Environ(), "TEAMREPOS_TEST_CHILD_DIR="+dir)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	want(t, err, nil)
	output, err := cmd.StdoutPipe()
	want(t, err, nil)
	want(t, cmd.Start(), nil)
	defer func() {
		input.Close()
		var exit *exec.ExitError
		if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 23 {
			t.Fatalf("child exit: %v", err)
		}
	}()
	var msg [5]byte
	_, err = io.ReadFull(output, msg[:])
	want(t, err, nil)
	if string(msg[:]) != "ready" {
		t.Fatalf("child: %q", msg)
	}
	f := setup()
	_, err = NewLocal(f, f, dir)
	want(t, err, os.ErrExist)
	legacy, err := os.OpenFile(filepath.Join(dir, lockName), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		legacy.Close()
		t.Fatal("legacy writer acquired live lock")
	}
	want(t, err, os.ErrExist)
}

func TestLocalLegacyLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	want(t, os.Mkdir(dir, 0700), nil)
	path := filepath.Join(dir, lockName)
	want(t, os.WriteFile(path, nil, 0600), nil)
	original, err := os.Lstat(path)
	want(t, err, nil)
	f := setup()
	for range 2 {
		_, err = NewLocal(f, f, dir)
		want(t, err, os.ErrExist)
		current, err := os.Lstat(path)
		want(t, err, nil)
		if !os.SameFile(original, current) {
			t.Fatal("replaced legacy lock")
		}
	}
	want(t, os.Remove(path), nil)
	openLocal(t, dir)
}

func TestLocalRejectsLinks(t *testing.T) {
	for _, name := range []string{"directory", "trailing", stateName, tempName, lockName, marker} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "private")
			target := filepath.Join(base, "target")
			if name == "directory" || name == "trailing" {
				want(t, os.Mkdir(target, 0700), nil)
				want(t, os.Symlink(target, dir), nil)
				if name == "trailing" {
					dir += "/"
				}
			} else {
				want(t, os.Mkdir(dir, 0700), nil)
				want(t, os.WriteFile(target, nil, 0600), nil)
				want(t, os.Symlink(target, filepath.Join(dir, name)), nil)
			}
			f := setup()
			if s, err := NewLocal(f, f, dir); err == nil {
				s.Close()
				t.Fatal("accepted symlink")
			}
		})
	}
}

func TestLocalClosePreservesReplacementLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := setup()
	s, err := NewLocal(f, f, dir)
	want(t, err, nil)
	path := filepath.Join(dir, lockName)
	want(t, os.Remove(path), nil)
	want(t, os.WriteFile(path, nil, 0600), nil)
	if s.Close() == nil {
		t.Fatal("missed replacement lock")
	}
	_, err = os.Lstat(path)
	want(t, err, nil)
}

func TestLocalRejectsSharedSnapshot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openLocal(t, dir)
	f.change(t, 0, Select, 2)
	want(t, f.Close(), nil)
	want(t, os.Link(filepath.Join(dir, stateName), filepath.Join(dir, "alias")), nil)
	_, err := NewLocal(f, f, dir)
	want(t, err, errInvalidState)
}
