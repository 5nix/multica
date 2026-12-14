package teammanaged

import (
	"bufio"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"reflect"
	"strings"
	"time"
)

// InputAuthority is provisioned independently by a trusted launcher. Plan
// hashes the exact canonical assignment, including the helper digest and
// selected inputs. Never derive these values from the requesting socket.
type InputAuthority struct {
	Role        string
	Claim       Claim
	Environment string
	Version     int64
	Plan        [32]byte
}

// Serve owns one private signer connection for the lifetime of one input
// helper. The caller checks the registration or independently verifies the
// running sandbox on each challenge. The two roles must use separate keys.
func (a InputAuthority) Serve(parent context.Context, conn net.Conn, key crypto.Signer, current func(context.Context, InputAuthority) bool) error {
	if conn == nil {
		return errProof
	}
	defer conn.Close()
	if key == nil || current == nil || a.Version < 0 || a.Plan == [32]byte{} || !a.Claim.valid() || !validLabel(a.Environment) || len(a.Environment) > 200 || strings.HasPrefix(a.Environment, "isolation/") {
		return errProof
	}
	env := a.Environment
	switch a.Role {
	case "machine":
	case "isolation":
		env = WitnessEnvironment(env, a.Version)
	default:
		return errProof
	}
	if raw, ok := key.(ed25519.PrivateKey); ok && len(raw) != ed25519.PrivateKeySize {
		return errProof
	}
	pub, ok := key.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return errProof
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	reader := bufio.NewReader(conn)
	seen := make(map[[32]byte]bool)
	for {
		f, err := readFrame(reader, 8192)
		if err == io.EOF && ctx.Err() == nil && len(seen) > 0 {
			return nil
		}
		if err != nil || ctx.Err() != nil || len(f.Nonce) != 32 || !reflect.DeepEqual(f, Frame{Op: a.Role, Claim: &a.Claim, Nonce: f.Nonce, Version: a.Version, Data: a.Plan[:]}) {
			return errProof
		}
		nonce := [32]byte(f.Nonce)
		// The supervisor has a 30-second lifetime and normally renews every eight seconds.
		if nonce == [32]byte{} || seen[nonce] || len(seen) >= 8 {
			return errProof
		}
		seen[nonce] = true
		if !current(ctx, a) || ctx.Err() != nil {
			return errProof
		}
		message := transcript(env, a.Claim, nonce)
		sig, err := key.Sign(rand.Reader, message, crypto.Hash(0))
		if err != nil || !ed25519.Verify(pub, message, sig) || ctx.Err() != nil || !current(ctx, a) || ctx.Err() != nil {
			return errProof
		}
		if WriteFrame(conn, Frame{Op: "proof", Nonce: f.Nonce, Proof: sig, Data: a.Plan[:]}) != nil {
			return errProof
		}
	}
}
