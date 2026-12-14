package teamexec

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teammanaged"
)

func TestLiveWitnessController(t *testing.T) {
	for _, helper := range []string{limiter, sandbox} {
		if _, err := os.Stat(helper); os.IsNotExist(err) {
			t.Skip("missing sandbox")
		}
	}
	path := buildIsolatedWorker(t, "./testdata/isolated-worker")
	b, err := os.ReadFile(path)
	check(t, err)
	c := teammanaged.Claim{Workspace: "00000001-0000-4000-8000-000000000001", Task: "00000001-0000-4000-8000-000000000002", Runtime: "00000001-0000-4000-8000-000000000003", Owner: "00000001-0000-4000-8000-000000000004", Generation: 9, Daemon: "supervisor", Provider: "fixture"}
	m, mk, err := ed25519.GenerateKey(nil)
	check(t, err)
	w, wk, err := ed25519.GenerateKey(nil)
	check(t, err)
	gate, err := teammanaged.NewGate("guest", []teammanaged.Enrollment{{Workspace: c.Workspace, Runtime: c.Runtime, Owner: c.Owner, Daemon: c.Daemon, Provider: c.Provider, Machine: m, Isolation: w}}, func(q teammanaged.Claim) bool { return q == c })
	check(t, err)
	for _, tc := range []string{"read", "revoke", "wrong digest", "wrong witness"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			server, client := net.Pipe()
			sent := false
			finished := make(chan error, 1)
			go func() {
				finished <- gate.Serve(ctx, server, func(ctx context.Context, q teammanaged.Claim, version int64, ch *teammanaged.Channel) error {
					p, err := gate.Identity().Acquire(ctx, q, ch.Prove)
					if err != nil {
						return err
					}
					defer p.Release()
					if version != 1 || !p.Valid(q) || ch.Send(teammanaged.Frame{Op: "ready"}) != nil {
						return denied
					}
					for {
						f, err := ch.Next(ctx)
						if err != nil {
							return err
						}
						switch f.Op {
						case "finish":
							return nil
						case "abort":
							return denied
						case "check", "file":
							reply := teammanaged.Frame{Op: "data"}
							if f.Op == "file" {
								if sent || f.File != "fixture" {
									return denied
								}
								if tc == "revoke" {
									reply.Op = "denied"
								} else {
									sent = true
									reply.Data = []byte("payload")
								}
							}
							if !p.Valid(q) || ch.Send(reply) != nil {
								return denied
							}
						default:
							return denied
						}
					}
				})
			}()
			signs := 0
			job := WitnessedInput{Executable: path, Selection: Selection{FileID: "fixture"}, Digest: sha256.Sum256(b), Claim: c, Version: 1,
				Machine: func(ctx context.Context, q teammanaged.Claim, n [32]byte) ([]byte, error) {
					return teammanaged.SignChallenge(mk, "guest", q, n)
				},
				Isolation: func(ctx context.Context, q teammanaged.Claim, n [32]byte) ([]byte, error) {
					signs++
					if tc == "wrong witness" {
						return nil, errors.New("witness refused")
					}
					return teammanaged.SignChallenge(wk, teammanaged.WitnessEnvironment("guest", 1), q, n)
				}}
			if tc == "wrong digest" {
				job.Digest[0] ^= 1
			}
			result := job.Run(ctx, client)
			serverErr := <-finished
			if tc == "revoke" && !errors.Is(result, teammanaged.ErrControllerRefused) {
				t.Fatalf("missing joined refusal: %v", result)
			}
			if ok := tc == "read"; (result == nil) != ok || (serverErr == nil) != ok || sent != ok || ctx.Err() != nil || ((signs == 0) != (tc == "wrong digest")) {
				t.Fatalf("server=%v controller=%v sent=%t signs=%d", serverErr, result, sent, signs)
			}
		})
	}
}
