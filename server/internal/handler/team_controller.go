package handler

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// PersonalSession belongs to the trusted controller, never the signing
// machine. Every operation inherits the controller's cancellation scope.
type PersonalSession struct {
	ctx       context.Context
	run       *PersonalRun
	operation *sync.Mutex // shared even when a caller copies the session value
}

func (s *PersonalSession) WithResources(use func(context.Context, PersonalResources) error) error {
	if s == nil || s.run == nil || s.ctx.Err() != nil || !s.operation.TryLock() {
		return teamfiles.ErrDenied
	}
	defer s.operation.Unlock()
	return s.run.WithResources(s.ctx, use)
}

func (s *PersonalSession) ReviewedTemplate() (ReviewedTemplate, error) {
	if s == nil || s.run == nil || s.ctx.Err() != nil {
		return ReviewedTemplate{}, teamfiles.ErrDenied
	}
	return s.run.ReviewedTemplate(s.ctx)
}

// Check idle sessions every four seconds and obtain a new signature on
// every second pass, well within the 30-second challenge lifetime.
const personalCheckInterval = 4 * time.Second

// ControlPersonalRun supervises a single assignment. The caller verifies
// isolation independently of the signer and joins all child processes before
// returning from use. Only a successful return permits committing any result.
// Version zero is for the initiator's own agent.
func (h *Handler) ControlPersonalRun(ctx context.Context, c teammanaged.Claim, version int64, prove teammanaged.Prover, use func(context.Context, *PersonalSession) error) error {
	ticker := time.NewTicker(personalCheckInterval)
	defer ticker.Stop()
	return h.controlPersonalRun(ctx, c, version, prove, use, ticker.C)
}

func (h *Handler) controlPersonalRun(parent context.Context, c teammanaged.Claim, version int64, prove teammanaged.Prover, use func(context.Context, *PersonalSession) error, ticks <-chan time.Time) (result error) {
	runs := h.personalRuns
	if runs == nil || version < 0 || prove == nil || use == nil || parent == nil || parent.Err() != nil {
		return teamfiles.ErrDenied
	}
	initial, cancel := context.WithTimeout(parent, personalCheckInterval)
	p, err := runs.identity.Acquire(initial, c, prove)
	cancel()
	if err != nil {
		return teamfiles.ErrDenied
	}
	defer p.Release()
	// Keep a durable, task-wide reservation across cancellation and
	// signature renewal. Losing a process or its connection is not evidence of
	// exit. An abandoned reservation therefore needs explicit reconciliation.
	ws, err := util.ParseUUID(c.Workspace)
	if err != nil {
		return teamfiles.ErrDenied
	}
	task, err := util.ParseUUID(c.Task)
	if err != nil {
		return teamfiles.ErrDenied
	}
	stamp, err := h.Queries.ReservePersonalController(parent, db.ReservePersonalControllerParams{WorkspaceID: ws, TaskID: task})
	if err != nil || !stamp.Valid {
		return teamfiles.ErrDenied
	}
	canRelease := true
	defer func() {
		if !canRelease {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(parent), personalCheckInterval)
		defer cancel()
		n, err := h.Queries.ReleasePersonalController(cleanup, db.ReleasePersonalControllerParams{
			WorkspaceID: ws, TaskID: task, Stamp: stamp,
		})
		if (err != nil || n != 1) && result == nil {
			result = teamfiles.ErrDenied
		}
	}()
	authority := personalAuthority{workspace: ws, resources: []pgtype.UUID{task}, stamps: []pgtype.UUID{stamp}}
	run, err := h.openPersonalSession(parent, c, p, version, authority)
	if err != nil {
		return err
	}
	defer run.Close()
	ctx, stop := context.WithCancel(parent)
	defer stop()
	runs.mu.Lock()
	if runs.active[c.Task] != run || run.closed.Load() || !runs.identity.Live(c, p) {
		runs.mu.Unlock()
		return teamfiles.ErrDenied
	}
	run.stopController = stop
	runs.mu.Unlock()

	// A slow child must stop receiving new grants as soon as its parent
	// withdraws, even when the child has not yet returned.
	unwatch := context.AfterFunc(parent, run.invalidate)
	defer unwatch()
	session := &PersonalSession{ctx: ctx, run: run, operation: new(sync.Mutex)}
	done := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		session.monitor(prove, ticks, done)
	}()
	// Also drain on panic or Goexit. An operation still running when use
	// returns has not been joined, so it must never yield a successful result.
	defer func() {
		stop()
		<-joined
		session.operation.Lock()
		session.operation.Unlock()
	}()
	if ctx.Err() != nil {
		return teamfiles.ErrDenied
	}
	// Panic and Goexit unwind defers without confirming a child joined.
	canRelease = false
	err = use(ctx, session)
	canRelease = true
	if err != nil {
		return err
	}
	if !session.operation.TryLock() {
		return teamfiles.ErrDenied
	}
	defer session.operation.Unlock()
	close(done)
	<-joined
	if ctx.Err() != nil || run.CheckAccess(ctx) != nil {
		return teamfiles.ErrDenied
	}
	runs.mu.Lock()
	defer runs.mu.Unlock()
	if runs.active[c.Task] != run || run.closed.Load() || ctx.Err() != nil || !runs.identity.Live(c, run.permit.Load()) {
		return teamfiles.ErrDenied
	}
	stop()
	return nil
}

func (s *PersonalSession) monitor(prove teammanaged.Prover, ticks <-chan time.Time, done <-chan struct{}) {
	renew := false
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-done:
			return
		case _, ok := <-ticks:
			if !ok {
				s.run.invalidate()
				return
			}
		}
		ctx, cancel := context.WithTimeout(s.ctx, personalCheckInterval)
		err := s.run.CheckAccess(ctx)
		if err == nil && renew {
			var next *teammanaged.Permit
			next, err = s.run.h.personalRuns.identity.Acquire(ctx, s.run.claim, prove)
			if err == nil {
				err = s.run.Renew(next)
				if err != nil {
					next.Release()
				}
			}
		}
		expired := ctx.Err() != nil
		cancel()
		if err != nil || expired {
			s.run.invalidate()
			return
		}
		renew = !renew
	}
}
