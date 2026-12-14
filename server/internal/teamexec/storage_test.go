//go:build darwin || linux

package teamexec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestStorageProcessRace(t *testing.T) {
	const env = "MULTICA_TEST_BROKER_DIR"
	if path := os.Getenv(env); path != "" {
		b := openBroker(t, path)
		_, err := io.ReadFull(os.Stdin, make([]byte, 1))
		check(t, err)
		a, err := b.start(alice, first, 1)
		if errors.Is(err, denied) {
			fmt.Println("claim denied")
			return
		}
		check(t, err)
		expect(t, a, request{"write", "sample", "winner"}, "")
		check(t, a.transition("lost"))
		fmt.Println("claim won")
		return
	}
	path := t.TempDir()
	b := openBroker(t, path)
	check(t, b.provision(alice))
	exe, err := os.Executable()
	check(t, err)
	reader, writer, err := os.Pipe()
	check(t, err)
	defer reader.Close()
	defer writer.Close()
	var output [2]bytes.Buffer
	var children [2]*exec.Cmd
	for i := range children {
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestStorageProcessRace$")
		cmd.Env = append(os.Environ(), env+"="+path)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = reader, &output[i], &output[i]
		check(t, cmd.Start())
		children[i] = cmd
	}
	_, err = writer.Write([]byte("go"))
	check(t, err)
	for i, cmd := range children {
		if err := cmd.Wait(); err != nil {
			t.Errorf("%v: %s", err, output[i].String())
		}
	}
	results := output[0].String() + output[1].String()
	if strings.Count(results, "claim won") != 1 || strings.Count(results, "claim denied") != 1 {
		t.Fatal(results)
	}
	_, err = b.start(alice, second, 2)
	reject(t, err)
	old := &attempt{b, record{Binding: alice, Node: *first, Generation: 1, Status: "active"}}
	check(t, old.transition("ready"))
	next := start(t, b, alice, first, 2)
	_, err = old.tool(request{"write", "sample", "late"})
	reject(t, err)
	expect(t, next, request{"read", "sample", ""}, "winner")
}

func TestStorageInterruptedStop(t *testing.T) {
	path := t.TempDir()
	b := openBroker(t, path)
	check(t, b.provision(alice))
	a := start(t, b, alice, first, 1)
	check(t, a.transition("lost"))
	name := "task-" + key(alice.Workspace, alice.Task)
	lost, err := b.root.ReadFile(name)
	check(t, err)
	check(t, b.root.Symlink(name, name+".new"))
	reject(t, a.transition("ready"))
	check(t, b.root.Remove(name+".new"))
	_, err = b.start(alice, second, 2)
	reject(t, err)

	// Simulate exit after publishing ready but before committing its digest.
	ready := a.issued
	ready.Status = "ready"
	data, err := json.Marshal(ready)
	check(t, err)
	check(t, b.root.WriteFile(name+".prev", lost, 0600))
	check(t, b.root.WriteFile(name, data, 0600))
	check(t, b.root.WriteFile(name+".new", []byte("partial"), 0600))
	peer := openBroker(t, path)
	_, err = peer.start(alice, second, 2)
	reject(t, err)
	restored, err := peer.root.ReadFile(name)
	check(t, err)
	if !bytes.Equal(restored, lost) {
		t.Fatal("lost writer was released")
	}
	check(t, a.transition("ready"))
	current := start(t, peer, alice, second, 2)
	check(t, b.root.WriteFile(name, data, 0600))
	_, err = b.start(alice, first, 2)
	reject(t, err)
	_, err = current.tool(request{"write", "sample", "late"})
	reject(t, err)
}

func TestStorageInvalidRecords(t *testing.T) {
	for _, kind := range []string{"hard", "soft", "missing", "oversize", "duplicate", "invalid state", "zero generation", "unknown node", "bad digest"} {
		t.Run(kind, func(t *testing.T) {
			b := openBroker(t, t.TempDir())
			check(t, b.provision(alice))
			a := start(t, b, alice, first, 1)
			name := "task-" + key(alice.Workspace, alice.Task)
			r := a.issued
			switch kind {
			case "hard":
				check(t, b.root.Link(name, "alias"))
			case "soft":
				check(t, b.root.Rename(name, "alias"))
				check(t, b.root.Symlink("alias", name))
			case "missing":
				check(t, b.root.Remove(name))
			case "bad digest":
				check(t, b.root.WriteFile(name+".sum", []byte("broken"), 0600))
			default:
				switch kind {
				case "invalid state":
					r.Status = "unknown"
				case "zero generation":
					r.Generation = 0
				case "unknown node":
					r.Node.Provider = "unknown"
				}
				data, err := json.Marshal(r)
				check(t, err)
				if kind == "duplicate" {
					data = append([]byte(`{"Status":"ready",`), data[1:]...)
				}
				if kind == "oversize" {
					data = make([]byte, maxRecordBytes+1)
				}
				check(t, b.root.WriteFile(name, data, 0600))
				check(t, b.root.WriteFile(name+".sum", digest(data), 0600))
			}
			_, err := a.tool(request{"write", "sample", "late"})
			reject(t, err)
			reject(t, a.transition("ready"))
			reject(t, b.revoke(alice))
			reject(t, b.provision(alice))
		})
	}
}

func TestStorageAtomicFiles(t *testing.T) {
	b := openBroker(t, t.TempDir())
	check(t, b.provision(alice))
	a := start(t, b, alice, first, 1)
	expect(t, a, request{"write", "sample", "original"}, "")
	scope := a.issued.scope("write") + "/"
	old, err := b.root.Open(scope + "sample")
	check(t, err)
	defer old.Close()
	check(t, b.root.Symlink(scope+"sample", toolStage))
	_, err = a.tool(request{"write", "sample", "broken"})
	reject(t, err)
	check(t, b.root.Remove(toolStage))
	check(t, b.root.WriteFile(toolStage, []byte("partial"), 0600))
	expect(t, a, request{"write", toolStage, "ordinary"}, "")
	expect(t, a, request{"read", toolStage, ""}, "ordinary")
	huge := strings.Repeat("x", maxToolBytes+1)
	_, err = a.tool(request{"write", "sample", huge})
	reject(t, err)
	expect(t, a, request{"read", "sample", ""}, "original")
	check(t, b.root.WriteFile(scope+"huge", []byte(huge), 0600))
	for _, op := range []string{"read", "write"} {
		_, err = a.tool(request{op, "huge", ""})
		reject(t, err)
	}
	expect(t, a, request{"write", "sample", "replacement"}, "")
	expect(t, a, request{"read", "sample", ""}, "replacement")
	data, err := io.ReadAll(old)
	check(t, err)
	if string(data) != "original" {
		t.Fatal("old inode was truncated")
	}
}

func TestStorageInterruptedProvision(t *testing.T) {
	path := t.TempDir()
	b := openBroker(t, path)
	name := "task-" + key(alice.Workspace, alice.Task)
	check(t, b.root.WriteFile(name+".sum", digest(nil), 0600))
	initial, err := json.Marshal(record{Binding: alice, Status: "ready"})
	check(t, err)
	check(t, b.root.WriteFile(name, initial, 0600))
	peer := openBroker(t, path)
	_, err = peer.start(alice, first, 1)
	reject(t, err)
	check(t, peer.provision(alice))
	start(t, b, alice, first, 1)
}
