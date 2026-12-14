package teammanaged

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// ErrControllerRefused means the server acknowledged a joined terminal
// report but did not accept the result. Transport errors provide no such proof.
var ErrControllerRefused = errors.New("controller refused result")

var errController = errors.New("invalid controller session")

// ControllerClient is scoped to one use callback. Only one read may be in flight.
type ControllerClient struct{ session *controllerSession }

type controllerSession struct {
	ctx          context.Context
	cancel       context.CancelCauseFunc
	requests     chan Frame
	replies      chan Frame
	state        atomic.Uint32
	requestsSent int
	useCtx       context.Context
	stopUse      context.CancelFunc
	claim        Claim
	version      int64
}

const (
	controllerIdle uint32 = iota
	controllerReading
	controllerClosed
)

// RunController owns an already authenticated private connection. Each prover
// must independently check the local assignment and its own environment.
// use must stop and reap all children before returning, including on error or
// cancellation. A panic closes the connection without attesting to exit.
func RunController(ctx context.Context, conn net.Conn, claim Claim, version int64, machine, isolation Prover, use func(context.Context, *ControllerClient) error) error {
	if conn == nil {
		return errController
	}

	if ctx == nil || !claim.valid() || version < 0 || machine == nil || isolation == nil || use == nil {
		conn.Close()
		return errController
	}
	if err := ctx.Err(); err != nil {
		conn.Close()
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	s := &controllerSession{ctx: ctx, claim: claim, version: version, cancel: cancel, requests: make(chan Frame), replies: make(chan Frame)}
	s.useCtx, s.stopUse = context.WithCancel(ctx)
	defer s.stopUse()
	var workers sync.WaitGroup
	workers.Go(func() {
		<-ctx.Done()
		conn.Close()
	})
	defer func() {
		cancel(context.Canceled)
		workers.Wait()
	}()
	incoming := make(chan Frame)
	workers.Go(func() {
		r := bufio.NewReader(conn)
		for {
			f, err := ReadFrame(r)
			if err != nil {
				cancel(err)
				return
			}
			select {
			case incoming <- f:
			case <-ctx.Done():
				return
			}
			if f.Op == "ok" || f.Op == "refused" {
				return
			}
		}
	})
	workers.Go(func() {
		defer func() {
			if recover() != nil {
				cancel(errController)
			}
		}()
		if err := s.exchange(conn, incoming, claim, version, machine, isolation); err != nil {
			cancel(err)
		}
	})
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-s.replies:
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	useErr := use(s.useCtx, &ControllerClient{s})
	if s.useCtx.Err() != nil {
		useErr = errors.Join(useErr, errController)
	}
	if s.state.Swap(controllerClosed) != controllerIdle {
		return errors.Join(useErr, errController)
	}
	op := "finish"
	if useErr != nil {
		op = "abort"
	}
	select {
	case <-ctx.Done():
		return errors.Join(useErr, context.Cause(ctx))
	case s.requests <- Frame{Op: op}:
	}
	select {
	case <-ctx.Done():
		return errors.Join(useErr, context.Cause(ctx))
	case reply := <-s.replies:
		if reply.Op == "refused" {
			return errors.Join(useErr, ErrControllerRefused)
		}
		return useErr
	}
}

func (s *controllerSession) exchange(conn net.Conn, incoming <-chan Frame, claim Claim, version int64, machine, isolation Prover) error {
	if err := WriteFrame(conn, Frame{Op: "open", Claim: &claim, Version: version}); err != nil {
		return err
	}
	expected := "challenge"
	declined, pending := false, false
	for {
		select {
		case <-s.ctx.Done():
			return context.Cause(s.ctx)
		case req := <-s.requests:
			if declined {
				if req.Op != "abort" && req.Op != "finish" {
					continue
				}
				req.Op = "abort"
			}
			if expected != "" || s.ctx.Err() != nil {
				return errController
			}
			if err := WriteFrame(conn, req); err != nil {
				return err
			}
			expected = "data"
			if req.Op == "finish" || req.Op == "abort" {
				expected = "ok"
			}
		case f := <-incoming:
			if f.Claim != nil || f.Version != 0 || f.File != "" || f.Installation != 0 || f.Repository != 0 ||
				f.Commit != "" || f.Path != "" || len(f.Proof) != 0 || len(f.Witness) != 0 ||
				(f.Op != "challenge" && len(f.Nonce) != 0) || (f.Op != "data" && len(f.Data) != 0) || len(f.Data) > 1<<20 {
				return errController
			}
			// A reply already in flight at refusal belongs to the cancelled read.
			if pending && (f.Op == "data" || f.Op == "denied") {
				pending = false
				continue
			}
			if f.Op == "stop" && (expected == "" || expected == "data" || expected == "ok") {
				s.stopUse()
				if expected != "ok" {
					expected = ""
				}
				continue
			}
			if f.Op == "challenge" && expected != "ready" {
				if declined || len(f.Nonce) != 32 || [32]byte(f.Nonce) == [32]byte{} {
					return errProof
				}
				reply, err := answerControllerChallenge(s.ctx, claim, f, machine, isolation)
				if err != nil {
					if expected == "challenge" || s.ctx.Err() != nil {
						return err
					}
					// A normal worker exit can race renewal. Stop all reads, explicitly
					// refuse the challenge, and keep the connection for the join receipt.
					declined = true
					s.stopUse()
					if expected == "data" {
						pending = true
						expected = ""
					}
					reply = Frame{Op: "decline"}
				}
				if err := WriteFrame(conn, reply); err != nil {
					return err
				}
				if expected == "challenge" {
					expected = "ready"
				}
				continue
			}
			if declined && f.Op == "ok" {
				return errController
			}
			if f.Op != expected && !(expected == "ok" && f.Op == "refused") && !(expected == "data" && f.Op == "denied") {
				return errController
			}
			select {
			case <-s.ctx.Done():
				return context.Cause(s.ctx)
			case s.replies <- f:
			}
			if expected == "ok" {
				return nil
			}
			expected = ""
		}
	}
}

func answerControllerChallenge(ctx context.Context, c Claim, f Frame, machine, isolation Prover) (Frame, error) {
	ctx, cancel := context.WithTimeout(ctx, proofLifetime)
	defer cancel()
	sign := func(prove Prover) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sig, err := prove(ctx, c, [32]byte(f.Nonce))
		if err != nil {
			return nil, err
		}
		if len(sig) != ed25519.SignatureSize {
			return nil, errProof
		}
		return sig, ctx.Err()
	}
	proof, err := sign(machine)
	if err != nil {
		return Frame{}, err
	}
	witness, err := sign(isolation)
	if err != nil {
		return Frame{}, err
	}
	return Frame{Op: "proof", Nonce: f.Nonce, Proof: proof, Witness: witness}, nil
}

func (c *ControllerClient) ReadFile(ctx context.Context, id string) ([]byte, error) {
	if id == "" || len(id) > maxRequestFrame || !utf8.ValidString(id) {
		return nil, errController
	}
	return c.read(ctx, Frame{Op: "file", File: id})
}

func (c *ControllerClient) ReadRepositoryFile(ctx context.Context, installation, repository int64, commit, path string) ([]byte, error) {
	if installation <= 0 || repository <= 0 || commit == "" || path == "" || len(commit) > maxRequestFrame || len(path) > maxRequestFrame || !utf8.ValidString(commit) || !utf8.ValidString(path) {
		return nil, errController
	}
	return c.read(ctx, Frame{Op: "repo", Installation: installation, Repository: repository, Commit: commit, Path: path})
}

func (c *ControllerClient) read(ctx context.Context, req Frame) ([]byte, error) {
	if c == nil || c.session == nil || ctx == nil {
		return nil, errController
	}
	s := c.session
	if !s.state.CompareAndSwap(controllerIdle, controllerReading) {
		return nil, errController
	}
	defer s.state.CompareAndSwap(controllerReading, controllerIdle)
	// Bound the actual encoded bytes, including JSON escapes.
	if b, err := json.Marshal(req); err != nil || len(b) > maxRequestFrame || s.requestsSent >= MaxRequests || s.useCtx.Err() != nil {
		return nil, errController
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, context.Cause(s.ctx)
	case <-s.useCtx.Done():
		return nil, errController
	case s.requests <- req:
		s.requestsSent++
	}
	select {
	case <-ctx.Done():
		// Responses have no request IDs. A late reply cannot safely be reused.
		if s.useCtx.Err() == nil {
			s.cancel(ctx.Err())
		}
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, context.Cause(s.ctx)
	case <-s.useCtx.Done():
		return nil, errController
	case reply := <-s.replies:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if reply.Op == "denied" {
			return nil, errors.New("controller resource denied")
		}
		return reply.Data, nil
	}
}

// CheckAccess revalidates the server-side assignment during a tool operation.
// The final receipt separately rechecks every input the session consumed.
func (c *ControllerClient) CheckAccess(ctx context.Context) error {
	_, err := c.read(ctx, Frame{Op: "check"})
	return err
}
