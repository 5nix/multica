package handler

import (
	"context"
	"crypto/rand"
	"sync"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamfiles"
)

// One controller operation may request multiple inputs. A receipt is only
// valid if all the inputs were delivered under the same continuous consent.
type resourceRead struct {
	run    *PersonalRun
	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	files      map[string]string
	receipt    *resourceRead
	failedRead bool
	repos      map[repoChoice]*repoConsent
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
	return r.withResources(parent, use, nil)
}

func (r *PersonalRun) withResources(parent context.Context, use func(context.Context, PersonalResources) error, receipt *resourceRead) error {
	if r == nil || use == nil || r.CheckAccess(parent) != nil {
		return teamfiles.ErrDenied
	}
	runs := r.h.personalRuns
	task := r.claim.Task
	ctx, cancel := context.WithCancel(parent)
	reader := &resourceRead{run: r, ctx: ctx, cancel: cancel, receipt: receipt}
	// Even if the caller handles a tool error, bytes already handed to
	// that tool make the session result unsafe without a valid receipt.
	if receipt != nil {
		defer func() {
			reader.mu.Lock()
			defer reader.mu.Unlock()
			if reader.receipt != nil && (len(reader.files) != 0 || len(reader.repos) != 0) {
				receipt.failedRead = true
			}
		}()
	}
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
	if err := reader.recheckRepositories(); err != nil {
		return err
	}
	if err := reader.CheckAccess(ctx); err != nil {
		return err
	}
	return reader.complete()
}

// A tool may finish well before the controller commits the result. Repeat
// remote authorization only for repositories the tool actually read. Do
// not hold the run lock during remote calls: withdrawal must remain local.
func (a *resourceRead) recheckRepositories() error {
	r := a.run
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, choice := range a.repos {
		if a.ctx.Err() != nil {
			return teamfiles.ErrDenied
		}
		ctx := context.WithValue(a.ctx, repoReadKey{}, choice)
		if r.h.TeamRepos == nil || r.h.TeamRepos.service.CheckRead(ctx, r.repoClaim(), key.repository) != nil {
			r.mu.Lock()
			if r.repos[key] == choice {
				delete(r.repos, key)
				r.grantsChanged()
			}
			r.mu.Unlock()
			return teamfiles.ErrDenied
		}
	}
	return nil
}

func (a *resourceRead) complete() error {
	r := a.run
	a.mu.Lock()
	defer a.mu.Unlock()
	// Serialize completion with withdrawal, including a revoke-and-grant pair.
	r.mu.Lock()
	defer r.mu.Unlock()
	if a.ctx.Err() != nil || r.closed.Load() {
		return teamfiles.ErrDenied
	}
	for key, choice := range a.repos {
		if r.repos[key] != choice || r.h.TeamRepos == nil || !r.h.FeatureFlags.IsEnabled(a.ctx, featureflags.TeamRepos, false) ||
			!r.h.TeamRepos.service.CurrentReadScope(choice.read, r.user, choice.scope, key.repository) {
			return teamfiles.ErrDenied
		}
	}
	for id, consent := range a.files {
		f, ok := r.files[id]
		if !ok || (consent != "" && consent != f.consent) || r.h.TeamFiles == nil || !r.h.FeatureFlags.IsEnabled(a.ctx, featureflags.TeamFiles, false) {
			return teamfiles.ErrDenied
		}
		revision, err := r.h.TeamFiles.Revision(r.fileContext(a.ctx), r.claim.Workspace, id)
		if err != nil || revision != f.revision || !f.current(a.ctx, r.h.Queries) {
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
	// The session operation lock serializes receipt updates. Keep the
	// first grant even if a later operation obtained a new one for the same ID.
	if receipt := a.receipt; receipt != nil {
		a.receipt = nil
		for id := range a.files {
			if _, seen := receipt.files[id]; !seen {
				receipt.files[id] = r.files[id].consent
			}
		}
		for key, choice := range a.repos {
			if _, seen := receipt.repos[key]; !seen {
				receipt.repos[key] = choice
			}
		}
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
	if err == nil {
		a.mu.Lock()
		if a.files == nil {
			a.files = make(map[string]string)
		}
		a.files[id] = ""
		a.mu.Unlock()
	}
	if a.ctx.Err() != nil {
		return nil, teamfiles.ErrDenied
	}
	return b, err
}

func (a *resourceRead) ReadRepositoryFile(ctx context.Context, installation, repository int64, commit, path string) ([]byte, error) {
	if a.ctx.Err() != nil {
		return nil, teamfiles.ErrDenied
	}
	key := repoChoice{installation, repository}
	a.run.mu.Lock()
	choice := a.run.repos[key]
	a.run.mu.Unlock()
	b, err := a.run.ReadRepositoryFile(ctx, installation, repository, commit, path)
	if err == nil {
		a.mu.Lock()
		if a.repos == nil {
			a.repos = make(map[repoChoice]*repoConsent)
		}
		a.repos[key] = choice
		a.mu.Unlock()
	}
	if a.ctx.Err() != nil {
		return nil, teamfiles.ErrDenied
	}
	return b, err
}
