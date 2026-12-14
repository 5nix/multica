package handler

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/attribution"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Personal execution requires a separate trusted controller. Neither an
// ordinary task token nor an update restriction can install one.
type personalRuns struct {
	identity *teammanaged.Identity
	mu       sync.Mutex
	active   map[string]*PersonalRun
	readers  map[string]*resourceRead
}

// ConfigurePersonalRuns is for startup only. The controller must verify live
// isolation (including private outputs) and the exact assignment independently.
func (h *Handler) ConfigurePersonalRuns(identity *teammanaged.Identity) error {
	if identity == nil || h.personalRuns != nil {
		return teamfiles.ErrDenied
	}
	h.personalRuns = &personalRuns{identity: identity, active: make(map[string]*PersonalRun), readers: make(map[string]*resourceRead)}
	return nil
}

type runFile struct {
	project  personalAuthority
	revision string
	ref      teamfiles.Selection
}

// PersonalRun stays in the trusted process. Never serialize it or return it
// to the machine which signed the challenge.
type PersonalRun struct {
	authority            personalAuthority
	h                    *Handler
	claim                teammanaged.Claim
	user, agent, session string
	reviewVersion        int64
	permit               atomic.Pointer[teammanaged.Permit]
	stopController       context.CancelFunc // protected by personalRuns.mu
	stopWatch            func() bool        // protected by personalRuns.mu
	closed               atomic.Bool
	mu                   sync.Mutex
	version              string
	files                map[string]runFile
	repos                map[repoChoice]*repoConsent
}

func (h *Handler) OpenPersonalRun(ctx context.Context, c teammanaged.Claim, p *teammanaged.Permit) (*PersonalRun, error) {
	return h.openPersonalRun(ctx, c, p, 0)
}

func (h *Handler) openPersonalRun(ctx context.Context, c teammanaged.Claim, p *teammanaged.Permit, reviewVersion int64) (*PersonalRun, error) {
	runs := h.personalRuns
	if runs == nil || !runs.identity.Valid(p, c) {
		return nil, teamfiles.ErrDenied
	}
	id, err := util.ParseUUID(c.Task)
	if err != nil {
		return nil, teamfiles.ErrDenied
	}
	t, err := h.Queries.GetAgentTask(ctx, id)
	if err != nil {
		return nil, teamfiles.ErrDenied
	}
	run := &PersonalRun{h: h, reviewVersion: reviewVersion, claim: c, user: uuidToString(t.InitiatorUserID), agent: uuidToString(t.AgentID), session: uuidToString(t.ChatSessionID), version: rand.Text(), files: make(map[string]runFile)}
	run.permit.Store(p)
	if err := run.watchAuthority(ctx, t); err != nil {
		return nil, err
	}
	if _, err := run.validate(ctx); err != nil {
		return nil, err
	}
	runs.mu.Lock()
	defer runs.mu.Unlock()
	if runs.active[c.Task] != nil || runs.readers[c.Task] != nil || len(runs.active) >= 1024 || !runs.identity.Attach(c, p, nil) {
		return nil, teamfiles.ErrDenied
	}
	runs.active[c.Task] = run
	run.watchLocked(runs, p)
	return run, nil
}

// An old callback can already be scheduled when the permit is renewed.
// Check ownership under the same lock used for replacement.
func (r *PersonalRun) watchLocked(runs *personalRuns, p *teammanaged.Permit) {
	if r.stopWatch != nil {
		r.stopWatch()
	}
	r.stopWatch = p.OnEnd(func() {
		runs.mu.Lock()
		defer runs.mu.Unlock()
		if r.permit.Load() == p {
			r.invalidateLocked(runs)
		}
	})
}

// Renew requires continuous authority. After a lapse the controller must
// close the handle and obtain new user consent.
func (r *PersonalRun) Renew(p *teammanaged.Permit) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.authorized() || !r.h.personalRuns.identity.Valid(p, r.claim) {
		return teamfiles.ErrDenied
	}
	runs := r.h.personalRuns
	runs.mu.Lock()
	defer runs.mu.Unlock()
	if runs.active[r.claim.Task] != r || r.closed.Load() || !runs.identity.Attach(r.claim, p, r.permit.Load()) {
		return teamfiles.ErrDenied
	}
	r.permit.Store(p)
	r.watchLocked(runs, p)
	return nil
}

// invalidate may run while the file grant lock is held. Losing the private
// context permanently retires this handle, even if access later returns.
func (r *PersonalRun) invalidate() {
	runs := r.h.personalRuns
	runs.mu.Lock()
	defer runs.mu.Unlock()
	r.invalidateLocked(runs)
}

func (r *PersonalRun) invalidateLocked(runs *personalRuns) {
	r.closed.Store(true)
	if r.stopWatch != nil {
		r.stopWatch()
		r.stopWatch = nil
	}
	if runs.active[r.claim.Task] == r {
		r.permit.Load().Release()
		if r.stopController != nil {
			// Keep the slot until the controller has joined its child.
			r.stopController()
		} else {
			delete(runs.active, r.claim.Task)
		}
		if reader := runs.readers[r.claim.Task]; reader != nil {
			reader.cancel()
		}
	}
}

func (r *PersonalRun) Close() {
	runs := r.h.personalRuns
	runs.mu.Lock()
	if r.stopController != nil {
		r.stopController()
		r.stopController = nil
	}
	r.invalidateLocked(runs)
	runs.mu.Unlock()
	r.mu.Lock()
	clear(r.files)
	clear(r.repos)
	r.mu.Unlock()
}

func (r *PersonalRun) authorized() bool {
	runs := r.h.personalRuns
	for !r.closed.Load() {
		p := r.permit.Load()
		if runs.identity.Valid(p, r.claim) {
			return !r.closed.Load()
		}
		// A renewal retires the old proof before publishing its replacement.
		// Wait for that publication before treating this as an authority loss.
		runs.mu.Lock()
		replaced := r.permit.Load() != p
		runs.mu.Unlock()
		if !replaced {
			return false
		}
	}
	return false
}

// Only an original human turn in the requester's own private context is
// eligible. A shared template must first resolve to a reviewed personal agent.
func (r *PersonalRun) validate(ctx context.Context) (db.Agent, error) {
	h, c := r.h, r.claim
	deny := func() (db.Agent, error) {
		if ctx.Err() == nil {
			r.invalidate()
		}
		return db.Agent{}, teamfiles.ErrDenied
	}
	if !r.authorized() || ctx.Err() != nil || h.TaskService == nil {
		return deny()
	}
	id, err := util.ParseUUID(c.Task)
	if err != nil {
		return deny()
	}
	t, err := h.Queries.GetAgentTask(ctx, id)
	if err != nil || t.Status != "running" || !t.StartedAt.Valid || !t.DispatchedAt.Valid ||
		t.DispatchedAt.Time.UnixMicro() <= 0 || uint64(t.DispatchedAt.Time.UnixMicro()) != c.Generation ||
		uuidToString(t.RuntimeID) != c.Runtime || uuidToString(t.AgentID) != r.agent ||
		!t.InitiatorUserID.Valid || uuidToString(t.InitiatorUserID) != r.user ||
		!t.OriginatorSource.Valid || t.OriginatorSource.String != attribution.SourceDirectHuman.String() ||
		uuidToString(t.ChatSessionID) != r.session || !personalChatOrigin(t) {
		return deny()
	}
	input, err := h.Queries.ListChatInputMessages(ctx, t.ID)
	if err != nil || !personalChatInput(t, input) {
		return deny()
	}
	if _, err := h.Queries.GetChannelTaskDelivery(ctx, t.ID); !errors.Is(err, pgx.ErrNoRows) {
		return deny()
	}
	a, err := h.Queries.GetAgent(ctx, t.AgentID)
	if err != nil || a.ArchivedAt.Valid || (a.OwnerID != t.InitiatorUserID) != (r.reviewVersion > 0) || uuidToString(a.WorkspaceID) != c.Workspace {
		return deny()
	}
	chat, err := h.Queries.GetPublicChatSessionInWorkspace(ctx, db.GetPublicChatSessionInWorkspaceParams{ID: t.ChatSessionID, WorkspaceID: a.WorkspaceID})
	if err != nil || chat.AgentID != a.ID || chat.CreatorID != t.InitiatorUserID || chat.ProjectID.Valid || chat.IsAgentIntro || chat.Status != "active" {
		return deny()
	}
	if _, err := h.Queries.GetChannelChatSessionBindingBySessionAny(ctx, chat.ID); !errors.Is(err, pgx.ErrNoRows) {
		return deny()
	}
	rt, err := h.Queries.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{WorkspaceID: a.WorkspaceID, ID: t.RuntimeID})
	if err != nil || rt.Status != "online" || rt.Provider != c.Provider || rt.Provider == "qoder_cloud" ||
		!rt.DaemonID.Valid || rt.DaemonID.String != c.Daemon || uuidToString(rt.OwnerID) != c.Owner ||
		!h.TeamManaged.BlocksCLIUpdate(rt.OwnerID, rt.DaemonID) || !service.RuntimeAllowsUser(rt, a.OwnerID) {
		return deny()
	}
	selected := a
	if service.IsTeamFallbackTask(t) {
		if selected, err = h.TaskService.ResolveTeamFallback(ctx, h.Queries, t, a); err != nil {
			return deny()
		}
	} else if t.RuntimeID != a.RuntimeID {
		return deny()
	}
	if r.reviewVersion > 0 {
		if !service.RuntimeAllowsUser(rt, t.InitiatorUserID) || t.SessionID.String != "" || t.WorkDir.String != "" || chat.SessionID.String != "" || chat.WorkDir.String != "" ||
			!r.reviewMatches(ctx, t, selected) {
			return deny()
		}
	}
	if ok, err := h.TaskService.MemberMayInvokeAgent(ctx, a.ID, t.InitiatorUserID); err != nil || !ok || !r.authority.current(ctx, h.Queries) || !r.authorized() {
		return deny()
	}
	return selected, nil
}

type personalRunKey struct{}

func (r *PersonalRun) fileContext(ctx context.Context) context.Context {
	return context.WithValue(context.WithValue(ctx, teamFileUserKey{}, r.user), personalRunKey{}, r)
}

func (a fileAccess) ResolveTask(ctx context.Context, ws, task string, read bool) (teamfiles.Attempt, error) {
	r, _ := ctx.Value(personalRunKey{}).(*PersonalRun)
	if r == nil || r.h != a.h || r.claim.Workspace != ws || r.claim.Task != task || !a.h.FeatureFlags.IsEnabled(ctx, featureflags.TeamFiles, false) {
		return teamfiles.Attempt{}, teamfiles.ErrDenied
	}
	m, err := a.Current(ctx, ws)
	if err != nil || m.User != r.user {
		return teamfiles.Attempt{}, teamfiles.ErrDenied
	}
	if _, err := r.validate(ctx); err != nil {
		return teamfiles.Attempt{}, err
	}
	return teamfiles.Attempt{Initiator: m, Task: task, Node: r.claim.Runtime, Generation: r.claim.Generation, Managed: true, Audience: teamfiles.Scope{Kind: teamfiles.Personal}}, nil
}

func (a fileAccess) VerifyIsolation(ctx context.Context, attempt teamfiles.Attempt) error {
	r, _ := ctx.Value(personalRunKey{}).(*PersonalRun)
	if r == nil || r.h != a.h || r.claim.Runtime != attempt.Node || r.claim.Generation != attempt.Generation || !r.authorized() {
		return teamfiles.ErrDenied
	}
	return nil
}

// ReadFile runs only inside the controller. The lock serializes reads with
// withdrawal. A persisted reference alone never restores the user's grant.
func (r *PersonalRun) ReadFile(ctx context.Context, id string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, ok := r.files[id]
	if !ok {
		return nil, teamfiles.ErrDenied
	}
	var data []byte
	err := teamfiles.ErrDenied
	if f.current(ctx, r.h.Queries) {
		data, err = r.h.TeamFiles.ReadTask(r.fileContext(ctx), f.ref)
	}
	if err != nil || !f.current(ctx, r.h.Queries) || !r.authorized() {
		delete(r.files, id)
		r.grantsChanged()
		if err != nil {
			return nil, err
		}
		return nil, teamfiles.ErrDenied
	}
	return data, nil
}

// CheckAccess lets the trusted tool broker fence a request before starting
// any I/O. Each actual read also checks the specific resource on both sides.
func (r *PersonalRun) CheckAccess(ctx context.Context) error {
	if r == nil {
		return teamfiles.ErrDenied
	}
	_, err := r.validate(ctx)
	return err
}
