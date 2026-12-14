package teammanaged

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"testing"
	"time"
)

func TestInputAuthority(t *testing.T) {
	for _, mode := range []string{"machine", "isolation", "different role", "different digest", "wrong version", "generation", "extra field", "revoked", "reuse", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			c := machineClaim()
			a := InputAuthority{Role: "machine", Claim: c, Environment: "guest", Version: 3, Plan: [32]byte{9}}
			if mode == "isolation" {
				a.Role = mode
			}
			pub, key, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			client, server := net.Pipe()
			defer client.Close()
			done := make(chan error, 1)
			calls := 0
			go func() {
				done <- a.Serve(ctx, server, key, func(ctx context.Context, expected InputAuthority) bool {
					calls++
					if expected != a {
						t.Error("authority was changed")
					}
					if mode == "cancel" {
						cancel()
					}
					return mode != "revoked" || calls < 2
				})
			}()
			f := Frame{Op: a.Role, Claim: &c, Version: 3, Nonce: bytes.Repeat([]byte{1}, 32), Data: bytes.Clone(a.Plan[:])}
			switch mode {
			case "different role":
				f.Op = "isolation"
			case "different digest":
				f.Data[0]++
			case "wrong version":
				f.Version++
			case "generation":
				c.Generation++
			case "extra field":
				f.File = "x"
			}
			reader := bufio.NewReader(client)
			for turn := range 2 {
				if turn == 1 && mode != "reuse" {
					f.Nonce[0]++
				}
				if err := WriteFrame(client, f); err != nil {
					t.Fatal(err)
				}
				reply, err := ReadFrame(reader)
				if mode == "machine" || mode == "isolation" || (mode == "reuse" && turn == 0) {
					domain := "guest"
					if mode == "isolation" {
						domain = WitnessEnvironment(domain, 3)
					}
					if err != nil || reply.Op != "proof" || !bytes.Equal(reply.Data, a.Plan[:]) || !bytes.Equal(reply.Nonce, f.Nonce) || !ed25519.Verify(pub, transcript(domain, c, [32]byte(f.Nonce)), reply.Proof) {
						t.Fatalf("bad proof: %v", err)
					}
					continue
				}
				if err == nil {
					t.Fatal("unauthorized proof")
				}
				break
			}
			client.Close()
			err = <-done
			if mode == "machine" || mode == "isolation" {
				if err != nil || calls != 4 {
					t.Fatalf("serve=%v checks=%d", err, calls)
				}
			} else if !errors.Is(err, errProof) {
				t.Fatalf("expected rejection, got %v", err)
			}
		})
	}
}

func TestInputAuthorityInvalidKey(t *testing.T) {
	a := InputAuthority{Role: "machine", Claim: machineClaim(), Environment: "guest", Plan: [32]byte{1}}
	c, s := net.Pipe()
	defer c.Close()
	err := a.Serve(t.Context(), s, ed25519.PrivateKey{1}, func(context.Context, InputAuthority) bool { t.Fatal("invalid key accepted"); return false })
	if !errors.Is(err, errProof) {
		t.Fatalf("unexpected result %v", err)
	}
}
