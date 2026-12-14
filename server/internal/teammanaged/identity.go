package teammanaged

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/util"
)

type Claim struct {
	Workspace, Task, Runtime, Owner, Daemon, Provider string
	Generation                                        uint64
}

const (
	machineProtocol = "multica/machine-challenge/v1\x00"
	proofLifetime   = 30 * time.Second
	maxProofs       = 1024
)

var errProof = errors.New("invalid or expired machine proof")

func validLabel(s string) bool {
	return len(s) > 0 && len(s) <= 256 && utf8.ValidString(s) && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

func (c Claim) valid() bool {
	for _, s := range []string{c.Workspace, c.Task, c.Runtime, c.Owner} {
		if len(s) != 36 {
			return false
		}
		id, err := util.ParseUUID(s)
		if err != nil || id.Bytes == [16]byte{} || util.UUIDToString(id) != s {
			return false
		}
	}
	return validLabel(c.Daemon) && validLabel(c.Provider) && c.Generation != 0
}

func transcript(environment string, c Claim, n [32]byte) []byte {
	b := []byte(machineProtocol)
	for _, field := range []string{environment, c.Workspace, c.Task, c.Runtime, c.Owner, c.Daemon, c.Provider} {
		b = binary.BigEndian.AppendUint16(b, uint16(len(field)))
		b = append(b, field...)
	}
	b = binary.BigEndian.AppendUint64(b, c.Generation)
	return append(b, n[:]...)
}

// SignChallenge takes the local environment and independently expected assignment.
func SignChallenge(key ed25519.PrivateKey, environment string, c Claim, n [32]byte) ([]byte, error) {
	if len(key) != ed25519.PrivateKeySize || !validLabel(environment) || !c.valid() || n == [32]byte{} {
		return nil, errProof
	}
	return ed25519.Sign(key, transcript(environment, c, n)), nil
}

type Identity struct{ issuer *issuer }

type issuer struct {
	environment string
	registered  func(Claim) (ed25519.PublicKey, bool)
	isolated    func(Claim) bool
	mu          sync.Mutex
	proofs      map[[32]byte]*proof
}

type proofState uint8

const (
	pending proofState = iota
	checking
	granted
)

type proof struct {
	claim    Claim
	key      [ed25519.PublicKeySize]byte
	expires  time.Time
	state    proofState
	attached bool
	permit   *Permit
	cancel   context.CancelFunc
}

// Permit is an opaque process-local handle. Copies have no authority.
type Permit struct {
	issuer   *issuer
	nonce    [32]byte
	lifetime context.Context
}

// OnEnd interrupts idle work as well as active requests. The returned stop
// function detaches a watcher on renewal. It never extends the original proof.
func (p *Permit) OnEnd(fn func()) func() bool {
	return context.AfterFunc(p.lifetime, fn)
}

// Caller holds the issuer lock. Cancellation schedules callbacks asynchronously.
func (a *issuer) retire(n [32]byte, r *proof) {
	delete(a.proofs, n)
	if r.cancel != nil {
		r.cancel()
	}
}

// NewIdentity is a trust boundary. registered must resolve a pre-enrolled key
// and check the current assignment and generation. isolated must independently
// inspect live isolation. Both checks must be concurrency-safe and repeatable.
func NewIdentity(environment string, registered func(Claim) (ed25519.PublicKey, bool), isolated func(Claim) bool) (*Identity, error) {
	if !validLabel(environment) || registered == nil || isolated == nil {
		return nil, errProof
	}
	return &Identity{&issuer{environment: environment, registered: registered, isolated: isolated, proofs: make(map[[32]byte]*proof)}}, nil
}

func (i *Identity) Challenge(c Claim) ([32]byte, error) {
	n, _, err := i.challenge(c, pending)
	return n, err
}

// Acquire reserves its challenge before exposing the nonce to the prover.
func (i *Identity) challenge(c Claim, state proofState) ([32]byte, *proof, error) {
	var n [32]byte
	if i == nil || i.issuer == nil || !c.valid() {
		return n, nil, errProof
	}
	a := i.issuer
	rand.Read(n[:])
	a.mu.Lock()
	now := time.Now()
	for nonce, r := range a.proofs {
		if !now.Before(r.expires) {
			a.retire(nonce, r)
		}
	}
	if n == [32]byte{} || a.proofs[n] != nil || len(a.proofs) >= maxProofs {
		a.mu.Unlock()
		return [32]byte{}, nil, errProof
	}
	// Track the lookup itself so Revoke can invalidate this machine's
	// outstanding requests without interrupting another machine's renewal.
	// Verify cannot consume the nonce until the lookup has completed.
	r := &proof{state: checking, claim: c, expires: now.Add(proofLifetime)}
	a.proofs[n] = r
	a.mu.Unlock()

	key, ok := a.registered(c)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.proofs[n] != r {
		return [32]byte{}, nil, errProof
	}
	if !ok || len(key) != ed25519.PublicKeySize || [32]byte(key) == [32]byte{} || !time.Now().Before(r.expires) {
		a.retire(n, r)
		return [32]byte{}, nil, errProof
	}
	r.key = [32]byte(key)
	r.state = state
	return n, r, nil
}

// Prover must independently verify the assignment before signing and
// return promptly on context cancellation. Acquire calls it synchronously.
type Prover func(context.Context, Claim, [32]byte) ([]byte, error)

// Acquire requests a single proof. The caller owns the returned permit
// and must release it when done. Signing time counts against its lifetime.
func (i *Identity) Acquire(ctx context.Context, c Claim, prove Prover) (*Permit, error) {
	if ctx == nil || prove == nil {
		return nil, errProof
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n, r, err := i.challenge(c, checking)
	if err != nil {
		return nil, err
	}
	a := i.issuer
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.proofs[n] == r && r.state == checking {
			a.retire(n, r)
		}
	}()
	ctx, cancel := context.WithDeadline(ctx, r.expires)
	defer cancel()
	a.mu.Lock()
	if a.proofs[n] != r {
		a.mu.Unlock()
		return nil, errProof
	}
	// Revoke can interrupt the prover before a permit exists.
	r.cancel = cancel
	a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sig, err := prove(ctx, c, n)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.finishVerify(ctx, c, n, r, sig)
}

// Verify consumes the challenge before calling external checks. A failed
// attempt requires a fresh challenge, including after an interrupted check.
func (i *Identity) Verify(c Claim, n [32]byte, signature []byte) (*Permit, error) {
	if i == nil || i.issuer == nil {
		return nil, errProof
	}
	a := i.issuer
	a.mu.Lock()
	r := a.proofs[n]
	if r == nil || r.state != pending || !time.Now().Before(r.expires) {
		a.mu.Unlock()
		return nil, errProof
	}
	r.state = checking
	a.mu.Unlock()
	return a.finishVerify(context.Background(), c, n, r, signature)
}

func (a *issuer) finishVerify(ctx context.Context, c Claim, n [32]byte, r *proof, signature []byte) (*Permit, error) {
	ok := r.claim == c && ed25519.Verify(r.key[:], transcript(a.environment, c, n), signature) && a.authorized(r)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.proofs[n] != r {
		return nil, errProof
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ok || !time.Now().Before(r.expires) {
		delete(a.proofs, n)
		return nil, errProof
	}
	r.state = granted
	lifetime, cancel := context.WithDeadline(context.Background(), r.expires)
	r.cancel = cancel
	r.permit = &Permit{issuer: a, nonce: n, lifetime: lifetime}
	return r.permit, nil
}

func (a *issuer) authorized(r *proof) bool {
	current := func() bool {
		key, ok := a.registered(r.claim)
		return ok && bytes.Equal(key, r.key[:])
	}
	// The assignment can change while the local isolation check is running.
	return current() && a.isolated(r.claim) && current()
}

// Valid pins the permit to this trusted issuer.
func (i *Identity) Valid(p *Permit, c Claim) bool {
	return i != nil && p != nil && i.issuer == p.issuer && p.Valid(c)
}

// Attach assigns a verified permit to one controller handle. The caller
// checks external authority with Valid before entering its publication lock.
// A renewal retires the exact old permit at the same instant.
func (i *Identity) Attach(c Claim, next, previous *Permit) bool {
	if i == nil || i.issuer == nil || next == nil || next.issuer != i.issuer {
		return false
	}
	a := i.issuer
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if !a.liveLocked(next, c, now) || a.proofs[next.nonce].attached {
		return false
	}
	if previous != nil {
		if previous.issuer != a || !a.liveLocked(previous, c, now) || !a.proofs[previous.nonce].attached {
			return false
		}
		a.retire(previous.nonce, a.proofs[previous.nonce])
	}
	a.proofs[next.nonce].attached = true
	return true
}

// Release drops this handle only. A second release or a copy has no effect.
func (p *Permit) Release() {
	if p == nil || p.issuer == nil {
		return
	}
	a := p.issuer
	a.mu.Lock()
	defer a.mu.Unlock()
	if r := a.proofs[p.nonce]; r != nil && r.permit == p {
		a.retire(p.nonce, r)
	}
}

// Live checks local proof continuity after Valid has run the external checks.
// All permits must be live at the same instant under the revocation lock.
func (i *Identity) Live(c Claim, permits ...*Permit) bool {
	if i == nil || i.issuer == nil || len(permits) == 0 {
		return false
	}
	a := i.issuer
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for _, p := range permits {
		if p == nil || p.issuer != a || !a.liveLocked(p, c, now) {
			return false
		}
	}
	return true
}

func (a *issuer) liveLocked(p *Permit, c Claim, now time.Time) bool {
	r := a.proofs[p.nonce]
	return r != nil && r.state == granted && r.permit == p && r.claim == c && now.Before(r.expires)
}

func (p *Permit) Valid(c Claim) bool {
	if p == nil || p.issuer == nil {
		return false
	}
	a, n := p.issuer, p.nonce
	a.mu.Lock()
	if !a.liveLocked(p, c, time.Now()) {
		a.mu.Unlock()
		return false
	}
	r := a.proofs[n]
	a.mu.Unlock()
	ok := a.authorized(r)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.proofs[n] != r {
		return false
	}
	if !ok || !time.Now().Before(r.expires) {
		a.retire(n, r)
		return false
	}
	return true
}

// Revoke invalidates outstanding challenges and permits. Withdraw the
// registration first to prevent new challenges for the same machine.
func (i *Identity) Revoke(owner, daemon string) {
	if i == nil || i.issuer == nil {
		return
	}
	a := i.issuer
	a.mu.Lock()
	defer a.mu.Unlock()
	for n, r := range a.proofs {
		if strings.EqualFold(r.claim.Owner, owner) && r.claim.Daemon == daemon {
			a.retire(n, r)
		}
	}
}
