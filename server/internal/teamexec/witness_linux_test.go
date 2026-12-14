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
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLiveWitness(t *testing.T) {
	path := buildIsolatedWorker(t, "./testdata/isolated-worker")
	b, err := os.ReadFile(path)
	check(t, err)
	digest := sha256.Sum256(b)
	pipes := func(t *testing.T) (*os.File, *os.File) {
		r, w, e := os.Pipe()
		check(t, e)
		t.Cleanup(func() { r.Close(); w.Close() })
		return r, w
	}
	t.Run("bare worker", func(t *testing.T) {
		in, _ := pipes(t)
		out, writer := pipes(t)
		cmd := exec.CommandContext(t.Context(), path, "hold")
		cmd.Env = []string{}
		cmd.Stdin, cmd.Stdout = in, writer
		check(t, cmd.Start())
		writer.Close()
		defer cmd.Wait()
		defer cmd.Process.Kill()
		_, err := io.ReadFull(out, make([]byte, 1))
		check(t, err)
		fd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
		check(t, err)
		v := &liveWitness{cmd.Process.Pid, os.Getpid(), os.NewFile(uintptr(fd), "bare"), digest, "hold"}
		defer v.Close()
		if !v.alive() || v.verify() == nil {
			t.Fatal("expected a live but unisolated worker")
		}
	})
	for _, helper := range []string{limiter, sandbox} {
		if _, err := os.Stat(helper); os.IsNotExist(err) {
			t.Skipf("missing %s", helper)
		}
	}
	for _, flag := range []string{"--remount-ro", "--unshare-uts"} {
		t.Run("missing "+flag, func(t *testing.T) {
			cmd, e := isolatedCommand(t.Context(), path, "hold")
			check(t, e)
			defer cmd.ExtraFiles[0].Close()
			idx := slices.Index(cmd.Args, flag)
			n := 1
			if flag == "--remount-ro" {
				n = 2
			}
			cmd.Args = slices.Delete(cmd.Args, idx, idx+n)
			r, w := pipes(t)
			cmd.ExtraFiles = append(cmd.ExtraFiles, w)
			cmd.Args = slices.Insert(cmd.Args, slices.Index(cmd.Args, sandbox)+1, "--info-fd", "4")
			in, _ := pipes(t)
			out, writer := pipes(t)
			cmd.Stdin, cmd.Stdout = in, writer
			check(t, cmd.Start())
			writer.Close()
			w.Close()
			defer cmd.Wait()
			defer cmd.Process.Kill()
			_, e = io.ReadFull(out, make([]byte, 1))
			check(t, e)
			var info struct {
				PID int `json:"child-pid"`
			}
			check(t, json.NewDecoder(r).Decode(&info))
			base := "/proc/" + strconv.Itoa(info.PID) + "/"
			if flag == "--remount-ro" {
				mounts, e := os.ReadFile(base + "mountinfo")
				check(t, e)
				if !strings.Contains(string(mounts), " / rw,") {
					t.Fatal("control root is not writable")
				}
			} else {
				host, e := os.Stat("/proc/self/ns/uts")
				check(t, e)
				child, e := os.Stat(base + "ns/uts")
				check(t, e)
				if !os.SameFile(host, child) {
					t.Fatal("control did not share UTS")
				}
			}
			fd, e := unix.PidfdOpen(info.PID, 0)
			check(t, e)
			v := &liveWitness{info.PID, cmd.Process.Pid, os.NewFile(uintptr(fd), "control"), digest, "hold"}
			defer v.Close()
			if !v.alive() || v.verify() == nil {
				t.Fatal("expected rejection of incomplete isolation")
			}
		})
	}
	t.Run("missing evidence", func(t *testing.T) {
		for _, data := range []string{"", "{}", `{"child-pid":1}`, `{"child-pid":2}{}`} {
			r, w := pipes(t)
			_, err := w.WriteString(data)
			check(t, err)
			w.Close()
			if v, e := observeWorker(t.Context(), r, os.Getpid(), "hold", digest); v != nil || e == nil {
				t.Fatal("accepted invalid launcher evidence")
			}
		}
	})
	t.Run("wrong build", func(t *testing.T) {
		in, _ := pipes(t)
		_, out := pipes(t)
		if cmd, v, e := startWitnessed(t.Context(), path, "hold", [32]byte{}, in, out); cmd != nil || v != nil || e == nil {
			t.Fatal("accepted untrusted build")
		}
	})
	t.Run("live and exited", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		in, reply := pipes(t)
		requests, out := pipes(t)
		cmd, v, e := startWitnessed(ctx, path, "silent", digest, in, out)
		check(t, e)
		defer v.Close()
		defer func() {
			if cmd.ProcessState == nil {
				cmd.Process.Kill()
				cmd.Wait()
			}
		}()
		in.Close()
		out.Close()
		check(t, v.verify())
		t.Logf("launcher=%d worker=%d uid=%d", cmd.Process.Pid, v.pid, os.Geteuid())
		wrong := *v
		wrong.digest[0] ^= 1
		if wrong.verify() == nil {
			t.Fatal("accepted another executable digest")
		}
		wrong = *v
		wrong.parent = os.Getpid()
		if wrong.verify() == nil {
			t.Fatal("accepted another launcher")
		}
		wrong = *v
		wrong.scenario = "hold"
		if wrong.verify() == nil {
			t.Fatal("accepted another scenario")
		}
		check(t, v.verify())
		_, e = io.ReadFull(requests, make([]byte, 1))
		check(t, e)
		_, e = reply.WriteString("{\"ok\":true}\n")
		check(t, e)
		check(t, cmd.Wait())
		if v.alive() || v.verify() == nil {
			t.Fatal("accepted exited worker")
		}
	})
	t.Run("closed witness", func(t *testing.T) {
		in, _ := pipes(t)
		_, out := pipes(t)
		cmd, v, e := startWitnessed(t.Context(), path, "hold", digest, in, out)
		check(t, e)
		defer cmd.Wait()
		defer cmd.Process.Kill()
		check(t, v.Close())
		if v.verify() == nil {
			t.Fatal("accepted closed pidfd")
		}
	})
}
