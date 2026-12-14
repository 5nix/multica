package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teammanaged"
)

func TestInputAssignment(t *testing.T) {
	j := assignment{Environment: "guest", Digest: strings.Repeat("ab", 32), Executable: "/fixture"}
	b, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	got, sum, err := parseAssignment(bytes.NewReader(b))
	if err != nil || got.Environment != j.Environment || sum[0] != 0xab {
		t.Fatal("valid launch metadata rejected")
	}
	for _, s := range []string{
		string(b) + "{}", "{\"environment\":\"x\"," + string(b[1:]), strings.Replace(string(b), "guest", "isolation/1/test", 1),
		strings.Replace(string(b), j.Digest, strings.ToUpper(j.Digest), 1), strings.Replace(string(b), "guest", "g\\u0000", 1), strings.Repeat("x", 8193),
	} {
		if _, _, err := parseAssignment(strings.NewReader(s)); err == nil {
			t.Fatal("accepted invalid launch metadata")
		}
	}
}

func TestInputSigner(t *testing.T) {
	j := assignment{Environment: "guest", Claim: teammanaged.Claim{Generation: 2}, Version: 7}
	raw, _ := json.Marshal(j)
	binding := sha256.Sum256(raw)
	n := [32]byte{1}
	for _, mode := range []string{"ok", "wrong nonce", "short", "extra field", "environment", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			prove := j.signer("isolation", a)
			if _, err := prove(ctx, teammanaged.Claim{Generation: 1}, n); err == nil {
				t.Fatal("wrong generation accepted")
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				req, err := teammanaged.ReadFrame(bufio.NewReader(b))
				if err != nil || !bytes.Equal(req.Data, binding[:]) || req.Op != "isolation" || !bytes.Equal(req.Nonce, n[:]) || req.Claim == nil || *req.Claim != j.Claim || req.Version != j.Version {
					t.Error("wrong challenge")
					return
				}
				reply := teammanaged.Frame{Op: "proof", Proof: make([]byte, ed25519.SignatureSize), Nonce: req.Nonce, Data: req.Data}
				switch mode {
				case "wrong nonce":
					reply.Nonce[0]++
				case "short":
					reply.Proof = reply.Proof[:32]
				case "extra field":
					reply.File = "x"
				case "environment":
					reply.Data = []byte("other")
				case "cancel":
					cancel()
					return
				}
				if err := teammanaged.WriteFrame(b, reply); err != nil {
					t.Error(err)
				}
			}()
			_, err := prove(ctx, j.Claim, n)
			<-done
			if (err == nil) != (mode == "ok") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}
