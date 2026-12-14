package handler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teammanaged"
)

func TestTeamControllerRenewal(t *testing.T) {
	for _, tc := range []string{"renew", "refused", "cancel during signature"} {
		t.Run(tc, func(t *testing.T) {
			x := personalChatFixture(t, false)
			parent, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ticks := make(chan time.Time)
			pending := make(chan struct{})
			count := 0
			prove := func(ctx context.Context, c teammanaged.Claim, n [32]byte) ([]byte, error) {
				count++
				if count == 2 {
					switch tc {
					case "refused":
						return nil, errors.New("permission withdrawn")
					case "cancel during signature":
						close(pending)
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				return x.prove(ctx, c, n)
			}
			var first, second *teammanaged.Permit
			err := testHandler.controlPersonalRun(parent, x.claim, 0, prove, func(ctx context.Context, s *PersonalSession) error {
				first = s.run.permit.Load()
				tick := func() {
					t.Helper()
					select {
					case ticks <- time.Now():
					case <-ctx.Done():
						t.Fatalf("early cancellation: %v", ctx.Err())
					}
				}
				tick()
				tick()
				if tc == "renew" {
					// The next tick cannot be received until the new proof is bound.
					tick()
					second = s.run.permit.Load()
					if first == second || first.Valid(x.claim) || !second.Valid(x.claim) {
						t.Fatal("expected exclusive new permit")
					}
					return s.WithResources(func(c context.Context, access PersonalResources) error { return access.CheckAccess(c) })
				}
				if tc == "cancel during signature" {
					select {
					case <-pending:
						cancel()
					case <-ctx.Done():
						t.Fatal("proof request not received")
					}
				}
				<-ctx.Done()
				if parent.Err() == context.DeadlineExceeded {
					t.Fatal("controller failed to stop")
				}
				requireNativeControlDenied(t, x, 0)
				return nil
			}, ticks)
			if count != 2 || (err == nil) != (tc == "renew") || first == nil || first.Valid(x.claim) || (second != nil && second.Valid(x.claim)) {
				t.Fatalf("count=%d err=%v", count, err)
			}
		})
	}
}

func TestTeamControllerJoinsReader(t *testing.T) {
	x := personalChatFixture(t, false)
	parent, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := make(chan struct{})
	finished := make(chan error, 1)
	err := testHandler.ControlPersonalRun(parent, x.claim, 0, x.prove, func(ctx context.Context, s *PersonalSession) error {
		go func() {
			copyOfSession := *s
			finished <- copyOfSession.WithResources(func(child context.Context, _ PersonalResources) error {
				close(started)
				<-child.Done()
				return child.Err()
			})
		}()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("reader not started")
		}
		return nil
	})
	if err == nil || parent.Err() != nil {
		t.Fatalf("unexpected completion: %v", err)
	}
	select {
	case result := <-finished:
		if result == nil {
			t.Fatal("orphan reader completed successfully")
		}
	case <-parent.Done():
		t.Fatal("orphan reader still running")
	}
	if err := testHandler.ControlPersonalRun(parent, x.claim, 0, x.prove, func(context.Context, *PersonalSession) error { return nil }); err != nil {
		t.Fatalf("slot not released after reader exit: %v", err)
	}
}
