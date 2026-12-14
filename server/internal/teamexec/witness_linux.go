package teamexec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type liveWitness struct {
	pid, parent int
	pidfd       *os.File
	digest      [sha256.Size]byte
	scenario    string
}

// Only for trusted fixed workers that wait for the broker. The caller owns
// cmd.Wait and witness.Close. Supply the digest from the trusted build.
func startWitnessed(ctx context.Context, path, scenario string, digest [sha256.Size]byte, stdin, stdout *os.File) (*exec.Cmd, *liveWitness, error) {
	cmd, err := isolatedCommand(ctx, path, scenario)
	if err != nil {
		return nil, nil, err
	}
	if len(cmd.ExtraFiles) != 1 {
		return nil, nil, denied
	}
	defer cmd.ExtraFiles[0].Close()
	if !matchesWorker(cmd.ExtraFiles[0], digest) {
		return nil, nil, denied
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer r.Close()
	defer w.Close()
	idx := slices.Index(cmd.Args, sandbox)
	if idx < 0 {
		return nil, nil, denied
	}
	cmd.Args = slices.Insert(cmd.Args, idx+1, "--info-fd", "4")
	cmd.ExtraFiles = append(cmd.ExtraFiles, w)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	if err = cmd.Start(); err != nil {
		return nil, nil, err
	}
	w.Close()
	witness, err := observeWorker(ctx, r, cmd.Process.Pid, scenario, digest)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, nil, denied
	}
	return cmd, witness, nil
}

func matchesWorker(f *os.File, digest [sha256.Size]byte) bool {
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(f, 0, (32<<20)+1))
	return err == nil && n > 0 && n <= 32<<20 && slices.Equal(h.Sum(nil), digest[:])
}

func observeWorker(ctx context.Context, r *os.File, parent int, scenario string, digest [sha256.Size]byte) (*liveWitness, error) {
	deadline := time.Now().Add(3 * time.Second)
	if err := r.SetReadDeadline(deadline); err != nil {
		return nil, denied
	}
	stop := context.AfterFunc(ctx, func() { r.Close() })
	defer stop()
	data, err := io.ReadAll(io.LimitReader(r, 4097))
	var info struct {
		PID int `json:"child-pid"`
	}
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &info) != nil || info.PID <= 1 {
		return nil, denied
	}
	fd, err := unix.PidfdOpen(info.PID, 0)
	if err != nil {
		return nil, denied
	}
	v := &liveWitness{pid: info.PID, parent: parent, pidfd: os.NewFile(uintptr(fd), "worker-pidfd"), digest: digest, scenario: scenario}
	// bwrap publishes the PID before exec. Never serve a request during setup.
	for ctx.Err() == nil && time.Now().Before(deadline) && v.alive() {
		exe, err := os.Readlink("/proc/" + strconv.Itoa(v.pid) + "/exe")
		if err == nil && (exe == "/worker" || exe == "/worker (deleted)") {
			if v.verify() == nil && ctx.Err() == nil {
				return v, nil
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
	v.Close()
	return nil, denied
}

func (v *liveWitness) Close() error { return v.pidfd.Close() }

func (v *liveWitness) alive() bool {
	conn, err := v.pidfd.SyscallConn()
	if err != nil {
		return false
	}
	live := false
	err = conn.Control(func(fd uintptr) {
		n, e := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
		live = e == nil && n == 0 && unix.PidfdSendSignal(int(fd), 0, nil, 0) == nil
	})
	return err == nil && live
}

// A readable pidfd means exit, even while /proc still has a zombie entry.
// Check both sides of the numeric PID lookups to reject reuse.
func (v *liveWitness) verify() error {
	if !v.alive() {
		return denied
	}
	pid := strconv.Itoa(v.pid)
	base := "/proc/" + pid + "/"
	status, err := os.ReadFile(base + "status")
	if err != nil {
		return denied
	}
	fields := map[string]string{}
	for line := range strings.Lines(string(status)) {
		key, value, ok := strings.Cut(line, ":")
		if ok {
			fields[key] = strings.Join(strings.Fields(value), " ")
		}
	}
	uid, gid := strconv.Itoa(os.Geteuid()), strconv.Itoa(os.Getegid())
	if uid == "0" || gid == "0" || fields["Pid"] != pid || fields["PPid"] != strconv.Itoa(v.parent) ||
		fields["NSpid"] != pid+" 1" || fields["TracerPid"] != "0" || fields["NoNewPrivs"] != "1" ||
		fields["Uid"] != strings.Repeat(uid+" ", 3)+uid || fields["Gid"] != strings.Repeat(gid+" ", 3)+gid {
		return denied
	}
	groups, ok := fields["Groups"]
	if !ok || (groups != "" && groups != gid) {
		return denied
	}
	for file, id := range map[string]string{"uid_map": uid, "gid_map": gid} {
		data, err := os.ReadFile(base + file)
		if err != nil || !slices.Equal(strings.Fields(string(data)), []string{id, id, "1"}) {
			return denied
		}
	}
	for _, key := range []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"} {
		if fields[key] != "0000000000000000" {
			return denied
		}
	}
	for _, name := range []string{"user", "mnt", "net", "pid", "ipc", "uts"} {
		host, e1 := os.Stat("/proc/self/ns/" + name)
		child, e2 := os.Stat(base + "ns/" + name)
		if e1 != nil || e2 != nil || os.SameFile(host, child) {
			return denied
		}
	}
	args, err := os.ReadFile(base + "cmdline")
	if err != nil || string(args) != "/worker\x00"+v.scenario+"\x00" {
		return denied
	}
	exe, err := os.Open(base + "exe")
	if err != nil {
		return denied
	}
	defer exe.Close()
	actual, e1 := exe.Stat()
	mounted, e2 := os.Stat(base + "root/worker")
	if e1 != nil || e2 != nil || !os.SameFile(actual, mounted) || !matchesWorker(exe, v.digest) {
		return denied
	}
	mounts, err := os.ReadFile(base + "mountinfo")
	if err != nil {
		return denied
	}
	want := map[string]bool{"/": true, "/worker": true}
	for line := range strings.Lines(string(mounts)) {
		f := strings.Fields(line)
		if len(f) < 10 || !want[f[4]] || !slices.Contains(strings.Split(f[5], ","), "ro") {
			return denied
		}
		delete(want, f[4])
	}
	if len(want) != 0 || !v.alive() {
		return denied
	}
	return nil
}

// Signal namespace init via its pinned descriptor. Killing the launcher
// first can orphan a worker that has not yet processed its parent death.
func (v *liveWitness) stop() error {
	conn, err := v.pidfd.SyscallConn()
	if err != nil {
		return err
	}
	var result error
	err = conn.Control(func(fd uintptr) { result = unix.PidfdSendSignal(int(fd), unix.SIGKILL, nil, 0) })
	if err != nil {
		return err
	}
	if result == unix.ESRCH {
		return nil
	}
	return result
}

// Allow namespace teardown to complete. Poll failure or a timeout does
// not establish that the worker has exited.
func (v *liveWitness) waitExited() bool {
	conn, err := v.pidfd.SyscallConn()
	if err != nil {
		return false
	}
	gone := false
	err = conn.Control(func(fd uintptr) {
		p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, e := unix.Poll(p, 1000)
		gone = e == nil && n == 1 && p[0].Revents&unix.POLLIN != 0
	})
	return err == nil && gone
}
