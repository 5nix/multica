package handler

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teammanaged"
)

func TestTeamPermitHandoff(t *testing.T) {
	for _, scenario := range []string{"expire during renewal", "retire during renewal", "expire before delivery", "revoke before delivery", "continuous renewal", "reuse before expiry", "renew during read"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const id = "c45b7262-026b-417d-a8a0-320cf8aa4301"
				c := teammanaged.Claim{Workspace: id, Task: id, Runtime: id, Owner: id, Daemon: "worker", Provider: "provider", Generation: 1}
				pub, key, err := ed25519.GenerateKey(nil)
				if err != nil {
					t.Fatal(err)
				}
				var duringCheck func()
				isolated := true
				identity, err := teammanaged.NewIdentity("test", func(teammanaged.Claim) (ed25519.PublicKey, bool) { return pub, true }, func(teammanaged.Claim) bool {
					if duringCheck != nil {
						duringCheck()
					}
					return isolated
				})
				if err != nil {
					t.Fatal(err)
				}
				issue := func() *teammanaged.Permit {
					t.Helper()
					n, err := identity.Challenge(c)
					if err != nil {
						t.Fatal(err)
					}
					sig, err := teammanaged.SignChallenge(key, "test", c, n)
					if err != nil {
						t.Fatal(err)
					}
					p, err := identity.Verify(c, n, sig)
					if err != nil {
						t.Fatal(err)
					}
					return p
				}
				h := &Handler{}
				if err := h.ConfigurePersonalRuns(identity); err != nil {
					t.Fatal(err)
				}
				runs := h.personalRuns
				r := &PersonalRun{h: h, claim: c}
				old := issue()
				if !identity.Attach(c, old, nil) {
					t.Fatal("initial permit rejected")
				}
				r.permit.Store(old)
				runs.active[c.Task] = r
				defer r.Close()
				// Leave the end notification undelivered until the operation has returned.
				reader := &resourceRead{run: r, ctx: context.Background(), cancel: func() {}}
				runs.readers[c.Task] = reader
				time.Sleep(20 * time.Second)
				next := issue()
				switch scenario {
				case "expire during renewal", "retire during renewal":
					checks := 0
					duringCheck = func() {
						checks++
						if checks != 2 {
							return
						}
						if scenario == "expire during renewal" {
							time.Sleep(10 * time.Second)
							return
						}
						isolated = false
						if old.Valid(c) {
							t.Fatal("old permit survived isolation loss")
						}
						isolated = true
					}
					if err := r.Renew(next); !errors.Is(err, teamfiles.ErrDenied) {
						t.Fatalf("renewed across permit lapse: %v", err)
					}
				case "expire before delivery":
					time.Sleep(10 * time.Second)
				case "revoke before delivery":
					identity.Revoke(c.Owner, c.Daemon)
				case "renew during read":
					checking, resume := make(chan struct{}), make(chan struct{})
					duringCheck = func() {
						duringCheck = nil
						close(checking)
						<-resume
					}
					done := make(chan bool, 1)
					go func() { done <- r.authorized() }()
					<-checking
					err := r.Renew(next)
					close(resume)
					if !<-done || err != nil || old.Valid(c) {
						t.Fatalf("continuous renewal interrupted a read: %v", err)
					}
					return
				case "reuse before expiry":
					if r.Renew(old) == nil {
						t.Error("renewed with the current permit")
					}
					if err := r.Renew(next); err != nil {
						t.Fatal(err)
					}
					if old.Valid(c) || r.Renew(old) == nil {
						t.Error("retired permit usable after replacement")
					}
					r.Close()
					if next.Valid(c) {
						t.Error("permit usable after close")
					}
					return
				case "continuous renewal":
					runs.mu.Lock()
					r.watchLocked(runs, old)
					// Simulate a watcher that can no longer be detached.
					r.stopWatch = nil
					runs.mu.Unlock()
					if err := r.Renew(next); err != nil {
						t.Fatal(err)
					}
					time.Sleep(10 * time.Second)
					synctest.Wait()
					if err := reader.complete(); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err := reader.complete(); !errors.Is(err, teamfiles.ErrDenied) {
					t.Fatalf("delivered after permit ended: %v", err)
				}
			})
		})
	}
}
