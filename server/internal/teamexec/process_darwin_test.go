package teamexec

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Build without the race runtime, which requires additional host access.
const isolatedProbeSource = `package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

func requireDenied(operation string, err error) {
	if !errors.Is(err, os.ErrPermission) {
		fmt.Fprintln(os.Stderr, operation, err)
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) != 2 || len(os.Environ()) != 0 || syscall.Getpgrp() != os.Getpid() {
		panic("unexpected arguments, environment or process group")
	}
	path := os.Args[1]
	_, err := os.ReadFile(path)
	requireDenied("read", err)
	requireDenied("overwrite", os.WriteFile(path, []byte("changed"), 0600))
	requireDenied("create", os.WriteFile(path+".new", nil, 0600))
	_, err = syscall.ForkExec(os.Args[0], []string{os.Args[0]}, &syscall.ProcAttr{Files: []uintptr{0, 1, 2}})
	requireDenied("spawn", err)
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err == nil {
		err = syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}})
		syscall.Close(fd)
	}
	requireDenied("loopback bind", err)
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		panic(err)
	}
	fmt.Printf("reply %s\n", input)
}
`

func TestIsolatedCommand(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	exe := filepath.Join(dir, "isolated-probe")
	if err := os.WriteFile(src, []byte(isolatedProbeSource), 0600); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-race=false", "-o", exe, src)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build probe: %v: %s", err, output)
	}
	t.Setenv("SYNTHETIC_MARKER", "parent")
	path := filepath.Join(t.TempDir(), "bait")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd, err := isolatedCommand(ctx, exe, path)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = strings.NewReader("hello")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || string(out) != "reply hello\n" {
		t.Fatalf("probe: %v stdout=%q stderr=%q", err, out, stderr.String())
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
		t.Fatalf("bait changed: %v", err)
	}
}

func TestIsolatedCommandRejectsInvalidProgram(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "not-executable")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, program := range []string{"relative", dir, file, filepath.Join(dir, "missing")} {
		if cmd, err := isolatedCommand(t.Context(), program); err == nil || cmd != nil {
			t.Errorf("accepted invalid program %q", program)
		}
	}
}
