package handler

import (
	"context"
	"crypto/ed25519"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/teammanaged"
)

func TestTeamControllerRenewalRevocationScope(t *testing.T) {
	for _, mode := range []struct {
		name    string
		version int64
	}{{"own", 0}, {"reviewed", 1}} {
		for _, scope := range []string{"other owner", "other daemon", "same machine"} {
			t.Run(mode.name+"/"+scope, func(t *testing.T) {
				x := personalChatFixture(t, mode.version > 0)
				b := x.claim
				a := b
				a.Task = uuid.NewString()
				switch scope {
				case "other owner":
					a.Owner = uuid.NewString()
				case "other daemon":
					a.Daemon += "-other"
				}
				same := scope == "same machine"
				pub, key, err := ed25519.GenerateKey(nil)
				if err != nil {
					t.Fatal(err)
				}
				var lookups, revokeAt atomic.Int64
				var id *teammanaged.Identity
				id, err = teammanaged.NewIdentity("fixture", func(c teammanaged.Claim) (ed25519.PublicKey, bool) {
					if c == b && lookups.Add(1) == revokeAt.Load() {
						id.Revoke(a.Owner, a.Daemon)
					}
					return pub, c == a || c == b
				}, func(c teammanaged.Claim) bool { return x.isolated.Load() && (c == a || c == b) })
				if err != nil {
					t.Fatal(err)
				}
				testHandler.personalRuns.identity = id
				sign := func(_ context.Context, c teammanaged.Claim, n [32]byte) ([]byte, error) {
					return teammanaged.SignChallenge(key, "fixture", c, n)
				}
				p, err := id.Acquire(t.Context(), a, sign)
				if err != nil || !id.Attach(a, p, nil) {
					t.Fatalf("attach revoked machine's permit: %v", err)
				}
				defer p.Release()

				parent, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				ticks := make(chan time.Time)
				signatures := 0
				prove := func(ctx context.Context, c teammanaged.Claim, n [32]byte) ([]byte, error) {
					signatures++
					if signatures == 2 && lookups.Load() != revokeAt.Load() {
						t.Error("revocation missed the renewal challenge lookup")
					}
					return sign(ctx, c, n)
				}
				err = testHandler.controlPersonalRun(parent, b, mode.version, prove, func(ctx context.Context, s *PersonalSession) error {
					first := s.run.permit.Load()
					// Both ticks check access before the second tick requests a
					// challenge. Measure the lookup cost for this session mode.
					start := lookups.Load()
					if err := s.run.CheckAccess(ctx); err != nil {
						return err
					}
					perCheck := lookups.Load() - start
					revokeAt.Store(lookups.Load() + 2*perCheck + 1)
					// Receiving a third tick requires publication of the new permit.
					for range 3 {
						select {
						case ticks <- time.Time{}:
						case <-ctx.Done():
							if !same || parent.Err() != nil || id.Live(b, first) {
								t.Errorf("unexpected controller stop: %v", ctx.Err())
							}
							if s.WithResources(func(context.Context, PersonalResources) error {
								t.Error("revoked session admitted a reader")
								return nil
							}) == nil {
								t.Error("revoked session retained access")
							}
							return nil
						}
					}
					next := s.run.permit.Load()
					if same || first == next || id.Live(b, first) || !id.Valid(next, b) {
						t.Error("unexpected renewal outcome")
					}
					if mode.version > 0 {
						snapshot, err := s.ReviewedTemplate()
						if err != nil || snapshot.Version != mode.version || snapshot.Owner != uuidToString(x.chat.member.UserID) {
							t.Errorf("reviewed instance lost after renewal: %v", err)
						}
					}
					return s.WithResources(func(child context.Context, access PersonalResources) error {
						return access.CheckAccess(child)
					})
				}, ticks)
				want := 2
				if same {
					want = 1
				}
				if id.Live(a, p) || signatures != want || (err != nil) != same {
					t.Fatalf("revoked permit live=%v signatures=%d err=%v", id.Live(a, p), signatures, err)
				}
			})
		}
	}
}
