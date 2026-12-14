package teammanaged

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"testing"
)

func TestPrivateControllerFrames(t *testing.T) {
	for _, b := range []string{"", `{"op":"file","op":"finish"}`, `{"op":"file","x":"y"}`, `{"op":"file"}{}`, `{"OP":"file"}`, "\xff"} {
		wire := binary.BigEndian.AppendUint32(nil, uint32(len(b)))
		if _, err := ReadFrame(bufio.NewReader(bytes.NewReader(append(wire, b...)))); err == nil {
			t.Fatal("accepted malformed frame")
		}
	}
	var buf bytes.Buffer
	data := bytes.Repeat([]byte{0, 255}, 1<<19)
	if err := WriteFrame(&buf, Frame{Op: "data", Data: data}); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(bufio.NewReader(&buf))
	if err != nil || !bytes.Equal(f.Data, data) {
		t.Fatal("lost binary data")
	}
	if err := WriteFrame(&buf, Frame{Op: "data", Data: append(data, 1)}); err == nil || buf.Len() != 0 {
		t.Fatal("published oversized input")
	}
	if _, err := ReadFrame(bufio.NewReader(bytes.NewReader([]byte{255, 255, 255, 255}))); err == nil {
		t.Fatal("unbounded allocation")
	}
}

func TestEnrollmentSeparatesAuthorities(t *testing.T) {
	c := machineClaim()
	m := machineKey(t).Public().(ed25519.PublicKey)
	w := machineKey(t).Public().(ed25519.PublicKey)
	e := Enrollment{Workspace: c.Workspace, Owner: c.Owner, Runtime: c.Runtime, Daemon: c.Daemon, Provider: c.Provider, Machine: m, Isolation: w}
	swapped := e
	swapped.Runtime = c.Task
	swapped.Machine, swapped.Isolation = w, m
	reused := e
	reused.Isolation = m
	for _, entries := range [][]Enrollment{nil, {e, e}, {e, swapped}, {reused}} {
		if _, err := NewGate("local", entries, func(Claim) bool { return true }); err == nil {
			t.Fatal("accepted ambiguous enrollment")
		}
	}
}
