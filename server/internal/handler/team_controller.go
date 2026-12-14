package handler

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	inputs    *resourceRead
	operation *sync.Mutex // shared even when a caller copies the session value
}

func (s *PersonalSession) WithResources(use func(context.Context, PersonalResources) error) error {
	if s == nil || s.run == nil || s.ctx.Err() != nil || !s.operation.TryLock() {
		return teamfiles.ErrDenied
	}
	defer s.operation.Unlock()
	return s.run.withResources(s.ctx, use, s.inputs)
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
// returning from use. Success attests to local completion only. Publishing
// requires a separate transactional check of the task generation and authority.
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
	slot := db.ReservePersonalControllerParams{WorkspaceID: ws, TaskID: task, Stamp: pgtype.UUID{Bytes: uuid.New(), Valid: true}}
	if err := h.reserveController(parent, slot); err != nil {
		return err
	}
	canRelease := true
	defer func() {
		if canRelease && !h.releaseController(parent, slot) && result == nil {
			result = teamfiles.ErrDenied
		}
	}()
	stamp := slot.Stamp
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
	invalidated := make(chan struct{})
	unwatch := context.AfterFunc(parent, func() {
		defer close(invalidated)
		run.invalidate()
	})
	// AfterFunc's stop only prevents a callback that has not started. Join an
	// in-flight invalidation before closing the handle and releasing its slot.
	defer func() {
		if !unwatch() {
			<-invalidated
		}
	}()
	inputs := &resourceRead{ctx: ctx, run: run, files: make(map[string]string), repos: make(map[repoChoice]*repoConsent)}
	session := &PersonalSession{ctx: ctx, run: run, operation: new(sync.Mutex), inputs: inputs}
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
	canRelease = !errors.Is(err, errControllerLost)
	if err != nil {
		return err
	}
	if !session.operation.TryLock() {
		return teamfiles.ErrDenied
	}
	defer session.operation.Unlock()
	// An operation may have finished before the caller withdrew an input.
	// Retain the original consent for every input through the final decision.
	if inputs.failedRead || inputs.recheckRepositories() != nil {
		return teamfiles.ErrDenied
	}
	close(done)
	<-joined
	if ctx.Err() != nil || run.CheckAccess(ctx) != nil {
		return teamfiles.ErrDenied
	}
	return inputs.complete()
}

// Wait for the INSERT reply before sending COMMIT. An interrupted
// statement can then be rolled back without racing a compensating DELETE.
func (h *Handler) reserveController(ctx context.Context, slot db.ReservePersonalControllerParams) error {
	tx, err := h.insertController(ctx, slot)
	if err != nil {
		return teamfiles.ErrDenied
	}
	if err := tx.Commit(ctx); err == nil {
		return nil
	}

	// COMMIT itself may still be in flight. Probe the same unique key
	// before compensating. A successful probe is never committed. Only
	// a conflict can require cleanup, and only our stamp can be removed.
	probe, cancel := context.WithTimeout(context.WithoutCancel(ctx), personalCheckInterval)
	defer cancel()
	if tx, err := h.insertController(probe, slot); err == nil {
		_ = tx.Rollback(probe)
	} else if errors.Is(err, pgx.ErrNoRows) {
		h.releaseController(probe, slot)
	}
	return teamfiles.ErrDenied
}

// A successful call hands its open transaction to the caller.
func (h *Handler) insertController(ctx context.Context, slot db.ReservePersonalControllerParams) (pgx.Tx, error) {
	if h.TxStarter == nil {
		return nil, teamfiles.ErrDenied
	}
	for attempt := 0; ; attempt++ {
		tx, err := h.TxStarter.Begin(ctx)
		if err != nil {
			return nil, err
		}
		stamp, err := h.Queries.WithTx(tx).ReservePersonalController(ctx, slot)
		if err == nil && stamp == slot.Stamp && ctx.Err() == nil {
			return tx, nil
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), personalCheckInterval)
		_ = tx.Rollback(cleanup)
		cancel()
		if err == nil {
			return nil, teamfiles.ErrDenied
		}
		// Only the admission trigger's lock conflict is retryable.
		var pgErr *pgconn.PgError
		if attempt >= 2 || !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 10 * time.Millisecond):
		}
	}
}

func (h *Handler) releaseController(parent context.Context, slot db.ReservePersonalControllerParams) bool {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(parent), personalCheckInterval)
	defer cancel()
	for attempt := 0; attempt < 2; attempt++ {
		ctx, stop := context.WithTimeout(cleanup, personalCheckInterval/2)
		n, err := h.Queries.ReleasePersonalController(ctx, db.ReleasePersonalControllerParams{WorkspaceID: slot.WorkspaceID, TaskID: slot.TaskID, Stamp: slot.Stamp})
		stop()
		if err == nil {
			return n == 1
		}
	}
	return false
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
