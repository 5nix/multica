package teammanaged

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestAcquireExclusiveChallenge(t *testing.T) {
	k, c := machineKey(t), machineClaim()
	id := machineIdentity(t, k, func(Claim) bool { return true })
	var n [32]byte
	var sig []byte
	p, err := id.Acquire(t.Context(), c, func(ctx context.Context, got Claim, nonce [32]byte) ([]byte, error) {
		if got != c || nonce == [32]byte{} {
			t.Fatal("unexpected assignment or nonce")
		}
		n = nonce
		var err error
		sig, err = SignChallenge(k, "test", c, n)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				if other, err := id.Verify(c, n, sig); err == nil || other != nil {
					t.Error("public verification claimed a reserved challenge")
				}
			})
		}
		wg.Wait()
		return sig, nil
	})
	if err != nil || !id.Valid(p, c) {
		t.Fatal("missing permit", err)
	}
	defer p.Release()
	if other, err := id.Verify(c, n, sig); err == nil || other != nil || !id.Live(c, p) {
		t.Fatal("replay affected permit")
	}
}

func TestAcquireFailureCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, c := machineKey(t), machineClaim()
		id := machineIdentity(t, k, func(Claim) bool { return true })
		n, s := signed(t, id, k, c)
		existing, err := id.Verify(c, n, s)
		if err != nil {
			t.Fatal(err)
		}
		defer existing.Release()
		calls := 0
		fail := errors.New("signing failed")
		for range maxProofs + 1 {
			p, err := id.Acquire(t.Context(), c, func(context.Context, Claim, [32]byte) ([]byte, error) { calls++; return nil, fail })
			if err == nil || p != nil {
				t.Fatal("accepted signing failure")
			}
		}
		if calls != maxProofs+1 || len(id.issuer.proofs) != 1 || !id.Live(c, existing) {
			t.Fatalf("after %d calls, %d proofs remain", calls, len(id.issuer.proofs))
		}
	})
}

func TestAcquireDeadline(t *testing.T) {
	for _, limit := range []time.Duration{time.Second, proofLifetime * 2} {
		t.Run(limit.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k, c := machineKey(t), machineClaim()
				id := machineIdentity(t, k, func(Claim) bool { return true })
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				p, err := id.Acquire(ctx, c, func(ctx context.Context, got Claim, n [32]byte) ([]byte, error) {
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) != min(proofLifetime, limit) {
						t.Fatal("wrong signing deadline")
					}
					<-ctx.Done()
					return SignChallenge(k, "test", got, n)
				})
				if p != nil || err == nil || len(id.issuer.proofs) != 0 {
					t.Fatal("late signature accepted or challenge leaked")
				}
			})
		})
	}
}

func TestAcquireSigningUsesPermitLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, c := machineKey(t), machineClaim()
		id := machineIdentity(t, k, func(Claim) bool { return true })
		p, err := id.Acquire(t.Context(), c, func(ctx context.Context, v Claim, n [32]byte) ([]byte, error) {
			time.Sleep(proofLifetime / 2)
			return SignChallenge(k, "test", v, n)
		})
		if err != nil || !id.Live(c, p) {
			t.Fatal("expected live permit", err)
		}
		defer p.Release()
		time.Sleep(proofLifetime / 2)
		if id.Live(c, p) {
			t.Fatal("signing extended the proof lifetime")
		}
	})
}

func TestAcquireWithdrawal(t *testing.T) {
	for _, reason := range []string{"cancel before", "cancel signing", "cancel isolation", "revoke signing", "revoke isolation", "wrong generation", "signature with error", "isolation denied"} {
		t.Run(reason, func(t *testing.T) {
			k, c := machineKey(t), machineClaim()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if reason == "cancel before" {
				cancel()
			}
			started, resume := make(chan struct{}), make(chan struct{})
			pause := func() { close(started); <-resume }
			id := machineIdentity(t, k, func(Claim) bool {
				if reason == "cancel isolation" || reason == "revoke isolation" {
					pause()
				}
				return reason != "isolation denied"
			})
			var nonce [32]byte
			done := make(chan struct{})
			go func() {
				defer close(done)
				p, err := id.Acquire(ctx, c, func(signCtx context.Context, v Claim, n [32]byte) ([]byte, error) {
					nonce = n
					switch reason {
					case "cancel before":
						t.Error("called prover after cancellation")
					case "cancel signing", "revoke signing":
						pause()
						if signCtx.Err() == nil {
							t.Error("withdrawal did not interrupt signing")
						}
					case "wrong generation":
						v.Generation++
					case "signature with error":
						s, _ := SignChallenge(k, "test", v, n)
						return s, errors.New("rejected")
					}
					return SignChallenge(k, "test", v, n)
				})
				if p != nil || err == nil {
					t.Error("unexpected permit")
				}
			}()
			select {
			case <-started:
				if reason == "cancel signing" || reason == "cancel isolation" {
					cancel()
				} else {
					id.Revoke(c.Owner, c.Daemon)
				}
				close(resume)
				<-done
			case <-done:
				if reason == "cancel signing" || reason == "revoke signing" || reason == "cancel isolation" || reason == "revoke isolation" {
					t.Fatal("missing interleaving")
				}
			}
			if len(id.issuer.proofs) != 0 {
				t.Fatal("proof leaked")
			}
			if nonce != [32]byte{} {
				sig, err := SignChallenge(k, "test", c, nonce)
				if err != nil {
					t.Fatal(err)
				}
				if p, err := id.Verify(c, nonce, sig); p != nil || err == nil {
					t.Fatal("failed acquisition replayed")
				}
			}
		})
	}
}
