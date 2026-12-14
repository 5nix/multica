package teamexec

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLinuxRejectsInvalidWorker(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "script")
	check(t, os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0700))
	exe := buildIsolatedWorker(t, "./testdata/isolated-worker")
	valid, err := staticWorker(exe)
	check(t, err)
	check(t, valid.Close())
	link := filepath.Join(dir, "link")
	check(t, os.Symlink(exe, link))
	for _, name := range []string{"relative", dir, script, link, filepath.Join(dir, "absent")} {
		if worker, err := staticWorker(name); worker != nil || !errors.Is(err, denied) {
			t.Fatal("accepted invalid executable", name)
		}
	}
	for _, args := range [][]string{nil, {"--bind"}, {"prepare", "extra"}, {"unknown"}} {
		if cmd, err := isolatedCommand(t.Context(), exe, args...); cmd != nil || err == nil {
			t.Fatal("accepted arguments", args)
		}
	}
	check(t, os.Chmod(exe, 0777))
	if worker, err := staticWorker(exe); worker != nil || !errors.Is(err, denied) {
		t.Fatal("accepted writable executable")
	}
}

func TestLinuxIsolation(t *testing.T) {
	for _, name := range []string{"/usr/bin/bwrap", "/usr/bin/prlimit"} {
		if _, err := os.Stat(name); errors.Is(err, fs.ErrNotExist) {
			t.Skipf("missing %s", name)
		}
	}
	exe := buildIsolatedWorker(t, "./testdata/linux-probe")
	bait := filepath.Join(t.TempDir(), "bait")
	check(t, os.WriteFile(bait, []byte("original"), 0600))
	addr := fmt.Sprintf("@teamexec-%d-%d", os.Getpid(), time.Now().UnixNano())
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	check(t, err)
	defer listener.Close()
	t.Setenv("SYNTHETIC_MARKER", "parent")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd, err := isolatedCommand(ctx, exe, "prepare")
	check(t, err)
	defer cmd.ExtraFiles[0].Close()
	cmd.Stdin = strings.NewReader(bait + "\n" + listener.Addr().String() + "\n")
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "isolated\n" {
		t.Fatalf("probe: %v %q", err, out)
	}
	data, err := os.ReadFile(bait)
	check(t, err)
	if string(data) != "original" {
		t.Fatal("host file changed")
	}
}
