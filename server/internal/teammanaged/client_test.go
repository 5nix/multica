package teammanaged

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestControllerGate(t *testing.T) {
	c := machineClaim()
	m, w := machineKey(t), machineKey(t)
	gate, err := NewGate("local", []Enrollment{{
		Workspace: c.Workspace, Runtime: c.Runtime, Owner: c.Owner, Daemon: c.Daemon, Provider: c.Provider,
		Machine: m.Public().(ed25519.PublicKey), Isolation: w.Public().(ed25519.PublicKey),
	}}, func(claim Claim) bool { return claim == c })
	if err != nil {
		t.Fatal(err)
	}
	prove := func(key ed25519.PrivateKey, env string) Prover {
		return func(ctx context.Context, claim Claim, n [32]byte) ([]byte, error) {
			if claim != c {
				return nil, errors.New("wrong assignment")
			}
			return SignChallenge(key, env, c, n)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, server := net.Pipe()
	done := make(chan error, 1)
	renewed := make(chan struct{})
	go func() {
		done <- gate.Serve(ctx, server, func(ctx context.Context, claim Claim, version int64, ch *Channel) error {
			if claim != c || version != 7 {
				return errors.New("wrong open")
			}
			for i := range 3 {
				if i == 2 {
					f, err := ch.Next(ctx)
					if err != nil || f.Op != "file" || f.File != "private" {
						return errors.New("expected file")
					}
				}
				permit, err := gate.Identity().Acquire(ctx, c, ch.Prove)
				if err != nil {
					return err
				}
				defer permit.Release()
				if i == 0 {
					if err := ch.Send(Frame{Op: "ready"}); err != nil {
						return err
					}
				}
				if i == 1 {
					close(renewed)
				}
			}
			if err := ch.Send(Frame{Op: "denied"}); err != nil {
				return err
			}
			f, err := ch.Next(ctx)
			if err != nil || f.Op != "repo" || f.Installation != 1 || f.Repository != 2 || f.Commit != "abc" || f.Path != "src/file" {
				return errors.New("expected repo")
			}
			if err := ch.Send(Frame{Op: "data", Data: []byte("contents")}); err != nil {
				return err
			}
			f, err = ch.Next(ctx)
			if err != nil || f.Op != "finish" {
				return errors.New("expected finish")
			}
			// A monitor may already have scheduled renewal when finish arrives.
			renew, cancelRenew := context.WithTimeout(ctx, time.Second)
			defer cancelRenew()
			permit, err := gate.Identity().Acquire(renew, c, ch.Prove)
			if err != nil {
				return err
			}
			permit.Release()
			return nil
		})
	}()
	var saved *ControllerClient
	err = RunController(ctx, client, c, 7, prove(m, "local"), prove(w, WitnessEnvironment("local", 7)), func(ctx context.Context, cc *ControllerClient) error {
		saved = cc
		select {
		case <-renewed:
		case <-ctx.Done():
			return ctx.Err()
		}
		if data, err := cc.ReadFile(ctx, "private"); err == nil || data != nil {
			return errors.New("expected denial")
		}
		data, err := cc.ReadRepositoryFile(ctx, 1, 2, "abc", "src/file")
		if err != nil || string(data) != "contents" {
			return errors.New("expected contents")
		}
		return nil
	})
	if serverErr := <-done; err != nil || serverErr != nil {
		t.Fatalf("client %v, server %v", err, serverErr)
	}
	if _, err := saved.ReadFile(ctx, "late"); err == nil {
		t.Fatal("client outlived use")
	}
}

type controllerPeer struct {
	t      *testing.T
	conn   net.Conn
	r      *bufio.Reader
	result chan error
}

func startControllerPeer(t *testing.T, use func(context.Context, *ControllerClient) error) *controllerPeer {
	t.Helper()
	return startSigningPeer(t, func(_ context.Context, _ Claim, n [32]byte) ([]byte, error) { return bytes.Repeat(n[:], 2), nil }, use)
}

func startSigningPeer(t *testing.T, prove Prover, use func(context.Context, *ControllerClient) error) *controllerPeer {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { server.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	if err := server.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	p := &controllerPeer{t, server, bufio.NewReader(server), make(chan error, 1)}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				p.result <- errors.New("callback panic")
			}
		}()
		p.result <- RunController(ctx, client, machineClaim(), 0, prove, prove, use)
	}()
	p.expect("open")
	return p
}

func (p *controllerPeer) expect(op string) {
	p.t.Helper()
	f, err := ReadFrame(p.r)
	if err != nil || f.Op != op {
		p.t.Fatalf("expected %s, got %q (%v)", op, f.Op, err)
	}
}

func (p *controllerPeer) send(f Frame) {
	p.t.Helper()
	if err := WriteFrame(p.conn, f); err != nil {
		p.t.Fatal(err)
	}
}

func (p *controllerPeer) ready() {
	p.t.Helper()
	p.send(Frame{Op: "challenge", Nonce: bytes.Repeat([]byte{1}, 32)})
	p.expect("proof")
	p.send(Frame{Op: "ready"})
}

func (p *controllerPeer) expectClosed() {
	p.t.Helper()
	if _, err := p.r.ReadByte(); !errors.Is(err, io.EOF) {
		p.t.Fatalf("expected EOF without exit frame, got %v", err)
	}
}

func TestControllerAbort(t *testing.T) {
	failed := errors.New("use failed")
	p := startControllerPeer(t, func(context.Context, *ControllerClient) error { return failed })
	p.ready()
	p.expect("abort")
	p.send(Frame{Op: "ok"})
	if err := <-p.result; !errors.Is(err, failed) {
		t.Fatal(err)
	}
	p.expectClosed()
}

func TestControllerMissingReceipt(t *testing.T) {
	p := startControllerPeer(t, func(context.Context, *ControllerClient) error { return nil })
	p.ready()
	p.expect("finish")
	p.conn.Close()
	if err := <-p.result; err == nil {
		t.Fatal("accepted missing receipt")
	}
}

func TestControllerPanic(t *testing.T) {
	p := startControllerPeer(t, func(context.Context, *ControllerClient) error { panic("unknown exit") })
	p.ready()
	p.expectClosed()
	if err := <-p.result; err == nil || err.Error() != "callback panic" {
		t.Fatalf("lost panic: %v", err)
	}
}

func TestControllerDisconnect(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	p := startControllerPeer(t, func(ctx context.Context, _ *ControllerClient) error {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil
	})
	p.ready()
	<-started
	p.conn.Close()
	if err := <-p.result; err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("disconnect: %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("returned before use stopped")
	}
}

func TestControllerRejectsUnexpectedFrames(t *testing.T) {
	for _, f := range []Frame{{Op: "ready"}, {Op: "challenge", Nonce: make([]byte, 31)}, {Op: "challenge", Nonce: make([]byte, 32)}, {Op: "data", Data: []byte("unexpected")}} {
		t.Run(f.Op, func(t *testing.T) {
			p := startControllerPeer(t, func(context.Context, *ControllerClient) error { t.Error("use called before proof"); return nil })
			p.send(f)
			p.expectClosed()
			if err := <-p.result; err == nil {
				t.Fatal("invalid handshake accepted")
			}
		})
	}
}

func TestControllerConcurrentAndCanceledRead(t *testing.T) {
	entered := make(chan *ControllerClient, 1)
	readCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := startControllerPeer(t, func(ctx context.Context, c *ControllerClient) error {
		entered <- c
		_, err := c.ReadFile(readCtx, "one")
		return err
	})
	p.ready()
	p.expect("file")
	copyClient := *<-entered
	if _, err := copyClient.ReadFile(t.Context(), "two"); err == nil {
		t.Fatal("concurrent read accepted")
	}
	cancel()
	p.expectClosed()
	if err := <-p.result; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestControllerDisconnectDuringRenewal(t *testing.T) {
	signing := make(chan struct{})
	started := make(chan struct{})
	p := startSigningPeer(t, func(ctx context.Context, _ Claim, n [32]byte) ([]byte, error) {
		if n[0] == 2 {
			close(signing)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return bytes.Repeat(n[:], 2), nil
	}, func(ctx context.Context, _ *ControllerClient) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	p.ready()
	<-started
	p.send(Frame{Op: "challenge", Nonce: bytes.Repeat([]byte{2}, 32)})
	<-signing
	p.conn.Close()
	if err := <-p.result; !errors.Is(err, io.EOF) {
		t.Fatalf("disconnect during renewal: %v", err)
	}
}

func TestControllerMalformedDenial(t *testing.T) {
	p := startControllerPeer(t, func(ctx context.Context, c *ControllerClient) error {
		data, err := c.ReadFile(ctx, "private")
		if data != nil || err == nil {
			t.Error("accepted invalid response")
		}
		return nil
	})
	p.ready()
	p.expect("file")
	p.send(Frame{Op: "denied", Data: []byte("unexpected")})
	p.expectClosed()
	if err := <-p.result; err == nil {
		t.Fatal("continued after invalid response")
	}
}

func TestControllerClosesReadsBeforeReceipt(t *testing.T) {
	client := make(chan *ControllerClient, 1)
	p := startControllerPeer(t, func(_ context.Context, c *ControllerClient) error {
		client <- c
		return nil
	})
	p.ready()
	p.expect("finish")
	if _, err := (<-client).ReadFile(t.Context(), "late"); err == nil {
		t.Fatal("accepted read after callback")
	}
	p.send(Frame{Op: "challenge", Nonce: bytes.Repeat([]byte{2}, 32)})
	p.expect("proof")
	p.send(Frame{Op: "ok"})
	if err := <-p.result; err != nil {
		t.Fatal(err)
	}
}

func TestControllerBadProof(t *testing.T) {
	p := startSigningPeer(t, func(context.Context, Claim, [32]byte) ([]byte, error) {
		return make([]byte, 63), nil
	}, func(context.Context, *ControllerClient) error {
		t.Error("use called after invalid proof")
		return nil
	})
	p.send(Frame{Op: "challenge", Nonce: bytes.Repeat([]byte{1}, 32)})
	p.expectClosed()
	if err := <-p.result; err == nil {
		t.Fatal("accepted invalid proof")
	}
}
