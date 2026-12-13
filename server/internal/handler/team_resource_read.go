package handler

import (
	"context"
	"crypto/rand"

	"github.com/multica-ai/multica/server/internal/teamfiles"
)

// One controller operation may request multiple inputs. A receipt is only
// valid if all the inputs were delivered under the same continuous consent.
type resourceRead struct {
	run    *PersonalRun
	ctx    context.Context
	cancel context.CancelFunc
}

// Called with the run lock. Cancellation interrupts the child, but admission
// stays occupied until the controller has joined it and returned.
func (r *PersonalRun) grantsChanged() {
	r.version = rand.Text()
	runs := r.h.personalRuns
	runs.mu.Lock()
	defer runs.mu.Unlock()
	if current := runs.readers[r.claim.Task]; current != nil && current.run == r {
		current.cancel()
	}
}

type PersonalResources interface {
	CheckAccess(context.Context) error
	ReadFile(context.Context, string) ([]byte, error)
	ReadRepositoryFile(context.Context, int64, int64, string, string) ([]byte, error)
}

// WithResources is for a trusted controller. The callback must use the
// supplied context to control its child and wait for exit before returning.
// It must not publish output before this method returns success.
func (r *PersonalRun) WithResources(parent context.Context, use func(context.Context, PersonalResources) error) error {
	if r == nil || use == nil || r.CheckAccess(parent) != nil {
		return teamfiles.ErrDenied
	}
	runs := r.h.personalRuns
	task := r.claim.Task
	ctx, cancel := context.WithCancel(parent)
	reader := &resourceRead{run: r, ctx: ctx, cancel: cancel}
	runs.mu.Lock()
	if runs.active[task] != r || runs.readers[task] != nil {
		runs.mu.Unlock()
		cancel()
		return teamfiles.ErrDenied
	}
	runs.readers[task] = reader
	runs.mu.Unlock()
	defer func() {
		runs.mu.Lock()
		cancel()
		delete(runs.readers, task)
		runs.mu.Unlock()
	}()
	if err := reader.CheckAccess(ctx); err != nil {
		return err
	}
	if err := use(ctx, reader); err != nil {
		return err
	}
	if err := reader.CheckAccess(ctx); err != nil {
		return err
	}
	return reader.complete()
}

func (a *resourceRead) complete() error {
	r := a.run
	// Serialize completion with withdrawal, including a revoke-and-grant pair.
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, f := range r.files {
		if !f.current(a.ctx, r.h.Queries) {
			delete(r.files, id)
			r.grantsChanged()
			return teamfiles.ErrDenied
		}
	}
	runs := r.h.personalRuns
	runs.mu.Lock()
	defer runs.mu.Unlock()
	if a.ctx.Err() != nil || r.closed.Load() || !runs.identity.Live(r.claim, r.permit.Load()) {
		return teamfiles.ErrDenied
	}
	return nil
}

func (a *resourceRead) CheckAccess(ctx context.Context) error {
	if a.ctx.Err() != nil || a.run.CheckAccess(ctx) != nil || a.ctx.Err() != nil {
		return teamfiles.ErrDenied
	}
	return nil
}

func (a *resourceRead) ReadFile(ctx context.Context, id string) ([]byte, error) {
	if a.ctx.Err() != nil {
		return nil, teamfiles.ErrDenied
	}
	b, err := a.run.ReadFile(ctx, id)
	if a.ctx.Err() != nil {
		return nil, teamfiles.ErrDenied
	}
	return b, err
}

func (a *resourceRead) ReadRepositoryFile(ctx context.Context, installation, repository int64, commit, path string) ([]byte, error) {
	if a.ctx.Err() != nil {
		return nil, teamfiles.ErrDenied
	}
	b, err := a.run.ReadRepositoryFile(ctx, installation, repository, commit, path)
	if a.ctx.Err() != nil {
		return nil, teamfiles.ErrDenied
	}
	return b, err
}
