package teammanaged

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Enrollment binds two independent authorities to one runtime. Neither
// public key is learned from the connection or the ordinary daemon.
type Enrollment struct {
	Workspace, Runtime, Owner, Daemon, Provider string
	Machine, Isolation                          ed25519.PublicKey
}

type Gate struct {
	environment string
	entries     map[string]Enrollment
	identity    *Identity
	mu          sync.Mutex
	active      map[Claim]*Channel
}

// The witness signs the review version as well as the exact assignment.
// The machine cannot substitute a signature from the other role.
func WitnessEnvironment(environment string, version int64) string {
	return "isolation/" + strconv.FormatInt(version, 10) + "/" + environment
}

func NewGate(environment string, entries []Enrollment, current func(Claim) bool) (*Gate, error) {
	if strings.HasPrefix(environment, "isolation/") || !validLabel(environment) || len(environment) > 200 || len(entries) == 0 || current == nil {
		return nil, errProof
	}
	g := &Gate{environment: environment, entries: make(map[string]Enrollment), active: make(map[Claim]*Channel)}
	roles := map[[32]byte]bool{}
	for _, e := range entries {
		c := Claim{Workspace: e.Workspace, Task: e.Runtime, Runtime: e.Runtime, Owner: e.Owner, Daemon: e.Daemon, Provider: e.Provider, Generation: 1}
		if !c.valid() || g.entries[e.Runtime].Runtime != "" {
			return nil, errProof
		}
		for role, k := range []ed25519.PublicKey{e.Machine, e.Isolation} {
			if len(k) != 32 || [32]byte(k) == [32]byte{} {
				return nil, errProof
			}
			if witness, ok := roles[[32]byte(k)]; ok && witness != (role == 1) {
				return nil, errProof
			}
			roles[[32]byte(k)] = role == 1
		}
		e.Machine = bytes.Clone(e.Machine)
		e.Isolation = bytes.Clone(e.Isolation)
		g.entries[e.Runtime] = e
	}
	id, err := NewIdentity(environment, func(c Claim) (ed25519.PublicKey, bool) {
		e, ok := g.entries[c.Runtime]
		return e.Machine, ok && e.Workspace == c.Workspace && e.Owner == c.Owner && e.Provider == c.Provider && e.Daemon == c.Daemon && current(c)
	}, func(c Claim) bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		ch := g.active[c]
		return ch != nil && ch.ctx.Err() == nil && time.Now().Before(ch.expires)
	})
	if err != nil {
		return nil, err
	}
	g.identity = id
	return g, nil
}

func (g *Gate) Identity() *Identity { return g.identity }

const (
	maxRequestFrame = 8192
	MaxRequests     = 256
)

type Channel struct {
	joined       chan struct{}
	disconnected chan struct{}
	gate         *Gate
	ctx          context.Context
	conn         net.Conn
	claim        Claim
	version      int64
	expires      time.Time // guarded by gate.mu
	write        sync.Mutex
	replies      chan Frame
	requests     chan Frame
}

// Serve takes ownership of a dedicated private connection from the trusted
// execution supervisor. Ordinary daemons must never have access to this socket.
func (g *Gate) Serve(parent context.Context, conn net.Conn, run func(context.Context, Claim, int64, *Channel) error) error {
	defer conn.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Cancellation stops the grant immediately. Allow a bounded exchange
	// on the transport so the supervisor can attest to reaping its children.
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now().Add(4 * time.Second)) })
	defer stop()
	if err := conn.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return errProof
	}
	reader := bufio.NewReader(conn)
	// Before open, there is no admitted task to drain.
	interrupt := context.AfterFunc(ctx, func() { conn.Close() })
	open, err := readFrame(reader, maxRequestFrame)
	if !interrupt() {
		return errProof
	}
	if err != nil || !validRequest(open) || open.Op != "open" || open.Claim == nil || !open.Claim.valid() || open.Version < 0 || conn.SetReadDeadline(time.Time{}) != nil {
		return errProof
	}
	ch := &Channel{joined: make(chan struct{}), disconnected: make(chan struct{}), gate: g, ctx: ctx, conn: conn, claim: *open.Claim, version: open.Version, replies: make(chan Frame, 1), requests: make(chan Frame, 1)}
	defer func() {
		g.mu.Lock()
		if g.active[ch.claim] == ch {
			delete(g.active, ch.claim)
		}
		g.mu.Unlock()
	}()
	go func() {
		defer close(ch.disconnected)
		finished := false
		for {
			f, err := readFrame(reader, maxRequestFrame)
			if err != nil || !validRequest(f) || (finished && f.Op != "proof" && f.Op != "decline") {
				cancel()
				return
			}
			queue := ch.requests
			switch f.Op {
			case "proof", "decline":
				queue = ch.replies
			case "file", "repo", "template", "check", "finish", "abort":
			default:
				cancel()
				return
			}
			// An in-flight renewal still needs its signed reply before the final receipt.
			if f.Op == "finish" || f.Op == "abort" {
				close(ch.joined)
				finished = true
			}
			select {
			case queue <- f:
			default:
				cancel()
				return
			}

		}
	}()
	if err := run(ctx, ch.claim, ch.version, ch); err != nil {
		select {
		case <-ch.joined:
			_ = ch.sendTerminal("refused")
		default:
		}
		return err
	}
	return ch.Send(Frame{Op: "ok"})
}

// StopAndWait accepts no resource operation as evidence of exit.
func (ch *Channel) StopAndWait() bool {
	select {
	case <-ch.joined:
		return true
	case <-ch.disconnected:
	default:
		if ch.sendTerminal("stop") == nil {
			select {
			case <-ch.joined:
				return true
			case <-ch.disconnected:
			case <-time.After(4 * time.Second):
			}
		}
	}
	// The reader closes joined before disconnected. Either may win a
	// select when the peer closes immediately after a complete receipt.
	select {
	case <-ch.joined:
		return true
	default:
		return false
	}
}

func (ch *Channel) sendTerminal(op string) error {
	ch.write.Lock()
	defer ch.write.Unlock()
	if ch.conn.SetWriteDeadline(time.Now().Add(4*time.Second)) != nil {
		return errProof
	}
	return WriteFrame(ch.conn, Frame{Op: op})
}

func (ch *Channel) Send(f Frame) error {
	_, err := ch.send(f)
	return err
}

// Admit distinguishes a cancelled admission before the first write from
// a possible delivery. The latter requires a confirmed supervisor exit.
func (ch *Channel) Admit() (attempted bool, err error) {
	return ch.send(Frame{Op: "ready"})
}

func (ch *Channel) send(f Frame) (bool, error) {
	ch.write.Lock()
	defer ch.write.Unlock()
	if ch.ctx.Err() != nil || ch.conn.SetWriteDeadline(time.Now().Add(4*time.Second)) != nil {
		return false, errProof
	}
	return true, WriteFrame(ch.conn, f)
}

func (ch *Channel) Next(ctx context.Context) (Frame, error) {
	select {
	case <-ctx.Done():
		return Frame{}, ctx.Err()
	case <-ch.ctx.Done():
		return Frame{}, ch.ctx.Err()
	case f := <-ch.requests:
		return f, nil
	}
}

func (ch *Channel) Prove(ctx context.Context, c Claim, n [32]byte) ([]byte, error) {
	if c != ch.claim || ctx.Err() != nil {
		return nil, errProof
	}
	start := time.Now()
	if err := ch.Send(Frame{Op: "challenge", Nonce: n[:]}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-ch.ctx.Done():
		return nil, errProof
	case f := <-ch.replies:
		g := ch.gate
		e, ok := g.entries[c.Runtime]
		if !ok || f.Op != "proof" || !bytes.Equal(f.Nonce, n[:]) ||
			!ed25519.Verify(e.Isolation, transcript(WitnessEnvironment(g.environment, ch.version), c, n), f.Witness) ||
			!ed25519.Verify(e.Machine, transcript(g.environment, c, n), f.Proof) {
			return nil, errProof
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if other := g.active[c]; other != nil && other != ch {
			return nil, errProof
		}
		g.active[c] = ch
		ch.expires = start.Add(12 * time.Second)
		return f.Proof, nil
	}
}

// A terminal acknowledgement may never carry resource data or a proof.
func validRequest(f Frame) bool {
	if len(f.Data) > 0 {
		return false
	}
	if f.Op != "open" && (f.Claim != nil || f.Version != 0) {
		return false
	}
	if f.Op != "proof" && (len(f.Nonce) > 0 || len(f.Proof) > 0 || len(f.Witness) > 0) {
		return false
	}
	if f.Op != "file" && f.File != "" {
		return false
	}
	return f.Op == "repo" || (f.Installation == 0 && f.Repository == 0 && f.Commit == "" && f.Path == "")
}
