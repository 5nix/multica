package teammanaged

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"net"
	"strconv"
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
	if !validLabel(environment) || len(environment) > 200 || len(entries) == 0 || current == nil {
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

type Channel struct {
	gate     *Gate
	ctx      context.Context
	conn     net.Conn
	claim    Claim
	version  int64
	expires  time.Time // guarded by gate.mu
	write    sync.Mutex
	replies  chan Frame
	requests chan Frame
}

// Serve takes ownership of a dedicated private connection from the trusted
// execution supervisor. Ordinary daemons must never have access to this socket.
func (g *Gate) Serve(parent context.Context, conn net.Conn, run func(context.Context, Claim, int64, *Channel) error) error {
	defer conn.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := conn.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return errProof
	}
	reader := bufio.NewReader(conn)
	open, err := readFrame(reader, 8192)
	if err != nil || open.Op != "open" || open.Claim == nil || !open.Claim.valid() || open.Version < 0 || conn.SetReadDeadline(time.Time{}) != nil {
		return errProof
	}
	ch := &Channel{gate: g, ctx: ctx, conn: conn, claim: *open.Claim, version: open.Version, replies: make(chan Frame, 1), requests: make(chan Frame, 1)}
	defer func() {
		g.mu.Lock()
		if g.active[ch.claim] == ch {
			delete(g.active, ch.claim)
		}
		g.mu.Unlock()
	}()
	go func() {
		finished := false
		for {
			f, err := readFrame(reader, 8192)
			if err != nil || (finished && f.Op != "proof") {
				cancel()
				return
			}
			queue := ch.requests
			switch f.Op {
			case "proof":
				queue = ch.replies
			case "file", "repo", "check", "finish", "abort":
			default:
				cancel()
				return
			}
			select {
			case queue <- f:
			default:
				cancel()
				return
			}
			// An in-flight renewal still needs its signed reply before the final receipt.
			if f.Op == "finish" || f.Op == "abort" {
				finished = true
			}
		}
	}()
	if err := run(ctx, ch.claim, ch.version, ch); err != nil {
		return err
	}
	return ch.Send(Frame{Op: "ok"})
}

func (ch *Channel) Send(f Frame) error {
	ch.write.Lock()
	defer ch.write.Unlock()
	if ch.ctx.Err() != nil || ch.conn.SetWriteDeadline(time.Now().Add(4*time.Second)) != nil {
		return errProof
	}
	return WriteFrame(ch.conn, f)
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
		if !ok || !bytes.Equal(f.Nonce, n[:]) ||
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
