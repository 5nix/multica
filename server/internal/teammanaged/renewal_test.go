package teammanaged

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestControllerExpiredWitnessDrain(t *testing.T) {
	for _, phase := range []string{"idle", "reading", "finishing"} {
		t.Run(phase, func(t *testing.T) {
			started := make(chan struct{})
			joined := make(chan struct{})
			p := startSigningPeer(t, func(ctx context.Context, c Claim, n [32]byte) ([]byte, error) {
				if n[0] == 2 {
					return nil, errProof
				}
				return bytes.Repeat(n[:], 2), nil
			}, func(ctx context.Context, c *ControllerClient) error {
				close(started)
				defer close(joined)
				switch phase {
				case "reading":
					return c.CheckAccess(ctx)
				case "idle":
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			})
			p.ready()
			<-started
			if phase == "reading" {
				p.expect("check")
			}
			if phase == "finishing" {
				p.expect("finish")
			}
			p.send(Frame{Op: "challenge", Nonce: bytes.Repeat([]byte{2}, 32)})
			f, err := ReadFrame(p.r)
			if err != nil || f.Op != "decline" || len(f.Proof) != 0 || len(f.Witness) != 0 {
				t.Fatalf("missing refusal after lost witness: %q %v", f.Op, err)
			}
			if phase == "reading" {
				p.send(Frame{Op: "data", Data: []byte("late")})
			}
			if phase != "finishing" {
				p.expect("abort")
			}
			select {
			case <-joined:
			default:
				t.Fatal("exit signalled before join")
			}
			p.send(Frame{Op: "refused"})
			if !errors.Is(<-p.result, ErrControllerRefused) {
				t.Fatal("missing terminal rejection")
			}
		})
	}
}

func TestControllerJoinedThenDisconnected(t *testing.T) {
	ch := &Channel{joined: make(chan struct{}), disconnected: make(chan struct{})}
	close(ch.joined)
	close(ch.disconnected)
	for range 100 {
		if !ch.StopAndWait() {
			t.Fatal("lost a confirmed join on disconnect")
		}
	}
}

func TestControllerCancelledBeforeAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ch := &Channel{ctx: ctx}
	if attempted, err := ch.Admit(); err == nil || attempted {
		t.Fatal("cancelled admission attempted a write")
	}
}
