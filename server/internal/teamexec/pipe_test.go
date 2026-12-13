//go:build darwin || linux

package teamexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func pipeAttempt(t *testing.T) *attempt {
	t.Helper()
	b := openBroker(t, t.TempDir())
	check(t, b.provision(alice))
	return start(t, b, alice, first, 1)
}

func TestServeToolsRoundTrip(t *testing.T) {
	a := pipeAttempt(t)
	const input = `{"op":"read","name":"sample"}
{"op":"write","name":"../sample","data":"bad"}
{"op":"unknown","name":"sample"}
{"name":"sample","data":"text\n\ud83d\ude00\\ud800","op":"write"}
{"op":"read","name":"sample"}
`
	var out bytes.Buffer
	check(t, a.serveTools(t.Context(), iotest.OneByteReader(strings.NewReader(input+toolCompletion)), &out))
	const want = `{"ok":false}
{"ok":false}
{"ok":false}
{"ok":true}
{"ok":true,"data":"text\n😀\\ud800"}
`
	if out.String() != want {
		t.Fatalf("unexpected replies %q", out.String())
	}
}

func TestServeToolsGeneration(t *testing.T) {
	a := pipeAttempt(t)
	in, child := io.Pipe()
	defer child.Close()
	defer in.Close()
	replies, out := io.Pipe()
	defer replies.Close()
	defer out.Close()
	done := make(chan error, 1)
	go func() {
		err := a.serveTools(t.Context(), in, out)
		in.CloseWithError(err)
		out.CloseWithError(err)
		done <- err
	}()
	reader := bufio.NewReader(replies)
	exchange := func(line, want string) {
		t.Helper()
		_, err := io.WriteString(child, line+"\n")
		check(t, err)
		buf, err := reader.ReadString('\n')
		check(t, err)
		if buf != want+"\n" {
			t.Fatalf("unexpected reply %q", buf)
		}
	}
	exchange(`{"op":"write","name":"sample","data":"original"}`, `{"ok":true}`)
	check(t, a.transition("ready"))
	next := start(t, a.broker, alice, first, 2)
	exchange(`{"op":"write","name":"sample","data":"stale"}`, `{"ok":false}`)
	exchange(`{"op":"read","name":"sample"}`, `{"ok":false}`)
	_, err := io.WriteString(child, toolCompletion)
	check(t, err)
	check(t, child.Close())
	check(t, <-done)
	expect(t, next, request{"read", "sample", ""}, "original")
}

func TestServeToolsMalformed(t *testing.T) {
	a := pipeAttempt(t)
	const write = `{"op":"write","name":"sample"}`
	for i, line := range []string{
		"", "null", "[]", "{}", `{"op":"write"}`, `{"name":"sample"}`,
		`{"Op":"write","name":"sample"}`,
		`{"op":"write","name":"sample","user":"A"}`,
		`{"op":"write","op":"write","name":"sample"}`,
		`{"op":"write","name":"sample","n\u0061me":"sample"}`,
		`{"op":"write","name":"sample","data":"","data":"x"}`,
		`{"op":"write","name":"sample","data":null}`,
		`{"op":"write","name":"sample","data":123}`,
		`{"op":"write","name":"sample","data":{}}`,
		`{"op":"write","name":"sample","data":"\ud800"}`,
		`{"op":"write","name":"sample","data":"\udc00"}`,
		`{"op":"write","name":"sample","data":"` + "\xff" + `"}`,
		write + write, write + " garbage", write[:len(write)-1],
		write + strings.Repeat(" ", maxToolLine-len(write)),
	} {
		var out bytes.Buffer
		if err := a.serveTools(t.Context(), strings.NewReader(line+"\n"+write+"\n"), &out); err == nil || out.Len() != 0 {
			t.Fatalf("case %d: err=%v reply=%q", i, err, out.String())
		}
	}
	for _, input := range []string{"", toolCompletion + toolCompletion, toolCompletion + write + "\n", toolCompletion + "x"} {
		if err := a.serveTools(t.Context(), strings.NewReader(input), io.Discard); err == nil {
			t.Fatalf("invalid stream completed: %q", input)
		}
	}
	if err := a.serveTools(t.Context(), strings.NewReader(write), io.Discard); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("partial line: %v", err)
	}
	missing(t, a, "read")
}

func TestServeToolsLimits(t *testing.T) {
	a := pipeAttempt(t)
	const read = `{"op":"read","name":"sample"}`
	full := read + strings.Repeat(" ", maxToolLine-len(read)-1) + "\n"
	for _, input := range []string{strings.Repeat(read+"\n", maxToolRequests), strings.Repeat(full, maxPipeBytes/maxToolLine)} {
		check(t, a.serveTools(t.Context(), strings.NewReader(input+toolCompletion), io.Discard))
		if err := a.serveTools(t.Context(), strings.NewReader(input+`{"op":"write","name":"sample"}`+"\n"), io.Discard); err == nil {
			t.Fatal("accepted excess request")
		}
		missing(t, a, "read")
	}
	expect(t, a, request{"write", "sample", strings.Repeat("<", maxToolLine)}, "")
	var out bytes.Buffer
	if err := a.serveTools(t.Context(), strings.NewReader(strings.Repeat(read+"\n", 3)), &out); err == nil || out.Len() > maxPipeBytes || bytes.Count(out.Bytes(), []byte("\n")) != 2 {
		t.Fatal("encoded response budget not enforced")
	}
}

func TestServeToolsErrors(t *testing.T) {
	a := pipeAttempt(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	const input = `{"op":"write","name":"sample"}` + "\n"
	if err := a.serveTools(ctx, strings.NewReader(input), io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	missing(t, a, "read")
	if err := a.serveTools(t.Context(), iotest.ErrReader(io.ErrClosedPipe), io.Discard); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	check(t, r.Close())
	defer w.Close()
	if err := a.serveTools(t.Context(), strings.NewReader(input), w); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
}
