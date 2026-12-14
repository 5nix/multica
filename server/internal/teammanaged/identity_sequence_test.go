package teammanaged

import (
	"context"
	"crypto/ed25519"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func acquireSignedPermit(i *Identity, c Claim, k ed25519.PrivateKey) (*Permit, error) {
	return i.Acquire(context.Background(), c, func(_ context.Context, v Claim, n [32]byte) ([]byte, error) {
		return SignChallenge(k, "test", v, n)
	})
}

func TestIdentityRevocationDuringRenewalLookup(t *testing.T) {
	for _, mode := range []string{"same", "other-daemon", "other-owner", "repeat"} {
		t.Run(mode, func(t *testing.T) {
			a, b := machineClaim(), machineClaim()
			switch mode {
			case "other-daemon", "repeat":
				b.Task = "43000000-0000-4000-8000-000000000003"
				b.Daemon = "worker:2"
			case "other-owner":
				b.Task = "43000000-0000-4000-8000-000000000003"
				b.Owner = "33000000-0000-4000-8000-000000000001"
			}
			k := machineKey(t)
			var interrupt, withdrawn atomic.Bool
			var i *Identity
			i, err := NewIdentity("test", func(c Claim) (ed25519.PublicKey, bool) {
				ok := c != a || !withdrawn.Load()
				if interrupt.Swap(false) {
					withdrawn.Store(true)
					i.Revoke(a.Owner, a.Daemon)
				}
				return k.Public().(ed25519.PublicKey), ok
			}, func(Claim) bool { return true })
			if err != nil {
				t.Fatal(err)
			}
			old, err := acquireSignedPermit(i, b, k)
			if err != nil {
				t.Fatal(err)
			}
			defer old.Release()
			if !i.Attach(b, old, nil) {
				t.Fatal("initial attach")
			}
			target := acquireAttachedPermit(t, i, a, k)
			defer target.Release()
			if mode == "repeat" {
				withdrawn.Store(true)
				i.Revoke(a.Owner, a.Daemon)
			}
			interrupt.Store(true)
			next, err := acquireSignedPermit(i, b, k)
			defer next.Release()
			if i.Live(a, target) {
				t.Fatal("target survived")
			}
			withdrawn.Store(false)
			live := i.Live(b, old)
			retry, retryErr := acquireSignedPermit(i, b, k)
			defer retry.Release()
			if retryErr != nil || !i.Valid(retry, b) {
				t.Fatal("retry failed")
			}
			if a == b {
				if live || next != nil || err == nil {
					t.Fatal("same-machine revoke lost")
				}
				return
			}
			if !live || err != nil || !i.Valid(next, b) || !i.Attach(b, next, old) {
				t.Fatalf("B attached -> B renewal lookup -> revoke A -> B renewal error=%v, original live=%v, fresh retry valid=true", err, live)
			}
		})
	}
}

func acquireAttachedPermit(t *testing.T, i *Identity, c Claim, k ed25519.PrivateKey) *Permit {
	t.Helper()
	p, err := acquireSignedPermit(i, c, k)
	if err != nil || !i.Valid(p, c) || !i.Attach(c, p, nil) {
		t.Fatalf("attach: %v", err)
	}
	return p
}

func TestIdentityReenrollWithOutstandingProofs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := machineClaim()
		b, d := a, a
		b.Task = "43000000-0000-4000-8000-000000000001"
		d.Task = "43000000-0000-4000-8000-000000000002"
		d.Daemon = "worker:2"
		k, h := machineKey(t), machineKey(t)
		var off, hold atomic.Bool
		resume := make(chan struct{})
		i, err := NewIdentity("test", func(c Claim) (ed25519.PublicKey, bool) {
			if c == d {
				return h.Public().(ed25519.PublicKey), true
			}
			return k.Public().(ed25519.PublicKey), !off.Load()
		}, func(c Claim) bool {
			if c == b && hold.Swap(false) {
				<-resume
			}
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		p, q, r := acquireAttachedPermit(t, i, a, k), acquireAttachedPermit(t, i, b, k), acquireAttachedPermit(t, i, d, h)
		defer r.Release()
		n, s := signed(t, i, k, b)
		pendingN, pendingS := signed(t, i, k, a)
		if i.Live(a, p, q) || i.Attach(a, q, p) || i.Valid(q, a) || !i.Valid(q, b) {
			t.Fatal("claim mismatch changed authority")
		}
		var ended atomic.Int32
		p.OnEnd(func() { ended.Add(1) })
		q.OnEnd(func() { ended.Add(1) })
		r.OnEnd(func() { ended.Add(10) })
		hold.Store(true)
		go func() {
			if v, e := i.Verify(b, n, s); v != nil || e == nil {
				t.Error("late verification accepted")
			}
		}()
		var signCtx context.Context
		var signingN [32]byte
		go func() {
			v, e := i.Acquire(context.Background(), a, func(ctx context.Context, c Claim, x [32]byte) ([]byte, error) {
				signCtx, signingN = ctx, x
				<-resume
				return SignChallenge(k, "test", a, x)
			})
			if v != nil || e == nil {
				t.Error("late signature accepted")
			}
		}()
		synctest.Wait()
		if hold.Load() || signCtx == nil || signCtx.Err() != nil {
			t.Fatal("barriers missing")
		}
		if v, e := i.Verify(b, n, s); v != nil || e == nil {
			t.Fatal("duplicate verify")
		}
		off.Store(true)
		i.Revoke(a.Owner, a.Daemon)
		i.Revoke(a.Owner, a.Daemon)
		synctest.Wait()
		if signCtx.Err() == nil || ended.Load() != 2 || i.Live(a, p) || i.Live(b, q) || !i.Valid(r, d) {
			t.Fatal("revocation scope")
		}
		if v, e := acquireSignedPermit(i, b, k); v != nil || e == nil {
			t.Fatal("withdrawn registration")
		}
		off.Store(false)
		fresh := acquireAttachedPermit(t, i, a, k)
		close(resume)
		synctest.Wait()
		late, _ := SignChallenge(k, "test", a, signingN)
		for _, x := range []struct {
			c Claim
			n [32]byte
			s []byte
		}{{a, signingN, late}, {a, pendingN, pendingS}, {b, n, s}} {
			if v, e := i.Verify(x.c, x.n, x.s); v != nil || e == nil {
				t.Fatal("replay after re-enrollment")
			}
		}
		p.Release()
		q.Release()
		p.Release()
		synctest.Wait()
		if ended.Load() != 2 || !i.Valid(fresh, a) || !i.Valid(r, d) || len(i.issuer.proofs) != 2 {
			t.Fatal("stale cleanup changed current permits")
		}
		fresh.Release()
		r.Release()
		synctest.Wait()
		if len(i.issuer.proofs) != 0 || ended.Load() != 12 {
			t.Fatal("cleanup")
		}
	})
}

func TestIdentityConcurrentRenewalWithDelayedRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, k := machineClaim(), machineKey(t)
		i := machineIdentity(t, k, func(Claim) bool { return true })
		old := acquireAttachedPermit(t, i, c, k)
		release := make(chan struct{})
		var calls atomic.Int32
		stop := old.OnEnd(func() { calls.Add(1); <-release; old.Release(); old.Release() })
		results := make(chan *Permit, 2)
		start := make(chan struct{})
		for range 2 {
			n, s := signed(t, i, k, c)
			p, e := i.Verify(c, n, s)
			if e != nil || !i.Valid(p, c) {
				t.Fatal("candidate")
			}
			go func() {
				<-start
				if i.Attach(c, p, old) {
					results <- p
					return
				}
				p.Release()
				results <- nil
			}()
		}
		close(start)
		x, y := <-results, <-results
		if x == nil {
			x, y = y, x
		}
		synctest.Wait()
		if x == nil || y != nil || stop() || calls.Load() != 1 || i.Live(c, old, x) || !i.Valid(x, c) {
			t.Fatal("renewal winner")
		}
		next, e := acquireSignedPermit(i, c, k)
		if e != nil || !i.Valid(next, c) || i.Attach(c, next, old) || !i.Attach(c, next, x) || i.Attach(c, next, x) {
			t.Fatal("stale predecessor or duplicate replacement")
		}
		close(release)
		synctest.Wait()
		if !i.Valid(next, c) || i.Live(c, x) || calls.Load() != 1 {
			t.Fatal("delayed callback")
		}
		next.Release()
		if len(i.issuer.proofs) != 0 {
			t.Fatal("leak")
		}
	})
}

func TestIdentityRotationDuringVerification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, k, h := machineClaim(), machineKey(t), machineKey(t)
		var rotated, hold atomic.Bool
		resume := make(chan struct{})
		i, e := NewIdentity("test", func(Claim) (ed25519.PublicKey, bool) {
			if rotated.Load() {
				return h.Public().(ed25519.PublicKey), true
			}
			return k.Public().(ed25519.PublicKey), true
		}, func(Claim) bool {
			if hold.Swap(false) {
				<-resume
			}
			return true
		})
		if e != nil {
			t.Fatal(e)
		}
		old := acquireAttachedPermit(t, i, c, k)
		candidate, e := acquireSignedPermit(i, c, k)
		if e != nil || !i.Valid(candidate, c) {
			t.Fatal("candidate")
		}
		n, s := signed(t, i, k, c)
		hold.Store(true)
		go func() {
			if p, e := i.Verify(c, n, s); e == nil || p != nil {
				t.Error("old key accepted")
			}
		}()
		synctest.Wait()
		if hold.Load() {
			t.Fatal("missing barrier")
		}
		rotated.Store(true)
		close(resume)
		synctest.Wait()
		if i.Valid(old, c) || i.Valid(candidate, c) || i.Attach(c, candidate, old) {
			t.Fatal("old key continuity")
		}
		fresh, e := acquireSignedPermit(i, c, h)
		if e != nil || !i.Valid(fresh, c) || i.Attach(c, fresh, old) || !i.Attach(c, fresh, nil) {
			t.Fatal("rotation recovery")
		}
		rotated.Store(false)
		if p, e := i.Verify(c, n, s); p != nil || e == nil || i.Live(c, old) || i.Live(c, candidate) || i.Valid(fresh, c) || len(i.issuer.proofs) != 0 {
			t.Fatal("rollback resurrected authority")
		}
	})
}

func TestIdentityRegistrationConsumesChallengeLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, k := machineClaim(), machineKey(t)
		slow := true
		i, err := NewIdentity("test", func(Claim) (ed25519.PublicKey, bool) {
			if slow {
				time.Sleep(proofLifetime)
			}
			return k.Public().(ed25519.PublicKey), true
		}, func(Claim) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		if n, err := i.Challenge(c); err == nil || n != [32]byte{} || len(i.issuer.proofs) != 0 {
			t.Fatal("expired lookup returned a usable nonce or retained a slot")
		}
		slow = false
		acquireAttachedPermit(t, i, c, k).Release()
	})
}
