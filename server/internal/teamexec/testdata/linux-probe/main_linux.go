package main

import (
	"bufio"
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "descendant" {
		time.Sleep(15 * time.Second)
		return
	}
	if os.Getenv("PWD") == "/" {
		os.Unsetenv("PWD")
	}
	if os.Getpid() != 1 || len(os.Args) != 2 || os.Args[1] != "prepare" || len(os.Environ()) != 0 {
		panic("unexpected process context")
	}
	input := bufio.NewScanner(os.Stdin)
	if !input.Scan() {
		panic("missing path")
	}
	bait := input.Text()
	if !input.Scan() {
		panic("missing address")
	}
	addr := input.Text()
	entries, err := os.ReadDir("/")
	if err != nil || len(entries) != 1 || entries[0].Name() != "worker" {
		panic("unexpected filesystem")
	}
	if _, err := os.ReadFile(bait); !os.IsNotExist(err) {
		panic("host file visible")
	}
	if os.WriteFile(bait, []byte("changed"), 0600) == nil || os.WriteFile("/new", nil, 0600) == nil {
		panic("writable root")
	}
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		panic(err)
	}
	if err = syscall.Connect(fd, &syscall.SockaddrUnix{Name: addr}); err != syscall.ECONNREFUSED {
		panic("host socket reachable or unexpected error")
	}
	syscall.Close(fd)
	for resource, max := range map[int]uint64{
		syscall.RLIMIT_CPU:    10,
		syscall.RLIMIT_AS:     2 << 30,
		syscall.RLIMIT_NOFILE: 64,
		syscall.RLIMIT_CORE:   0,
		syscall.RLIMIT_FSIZE:  32 << 20,
		unix.RLIMIT_NPROC:     512,
	} {
		var r syscall.Rlimit
		if syscall.Getrlimit(resource, &r) != nil || r.Max > max {
			panic("missing resource limit")
		}
	}
	// A detached writer must lose its inherited pipe when PID 1 exits.
	if _, err := syscall.ForkExec("/worker", []string{"/worker", "descendant"}, &syscall.ProcAttr{
		Files: []uintptr{0, 1, 2}, Sys: &syscall.SysProcAttr{Setsid: true},
	}); err != nil {
		panic(err)
	}
	fmt.Println("isolated")
}
