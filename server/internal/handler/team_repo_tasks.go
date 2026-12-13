package handler

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teamrepos"
)

type repoChoice struct{ installation, repository int64 }
type repoConsent struct {
	run   *PersonalRun
	key   repoChoice
	scope teamrepos.Scope
	read  teamrepos.ReadScope
}
type repoReadKey struct{}

func (h *Handler) TeamRepoTasks(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	a := h.TeamRepos
	if a == nil || !h.FeatureFlags.IsEnabled(req.Context(), featureflags.TeamRepos, false) {
		http.NotFound(w, req)
		return
	}
	if _, ok := a.catalog.(*teamrepos.GitHubCatalog); !ok {
		http.NotFound(w, req)
		return
	}
	user, ok := h.teamRepoActor(w, req)
	if !ok {
		return
	}
	inst, err := strconv.ParseInt(chi.URLParam(req, "installationId"), 10, 64)
	ids := req.URL.Query()["repository_id"]
	if err != nil || inst <= 0 || len(ids) != 1 {
		writeError(w, 400, "invalid installation or repository")
		return
	}
	repo, err := strconv.ParseInt(ids[0], 10, 64)
	if err != nil || repo <= 0 {
		writeError(w, 400, "invalid repository")
		return
	}
	_, scope, _, ok := a.catalog.Manager(user, inst)
	if !ok || scope.Source != teamrepos.Personal {
		teamRepoError(w, teamrepos.ErrDenied)
		return
	}
	ctx := context.WithValue(req.Context(), repoSessionKey{}, user)
	read, err := a.service.PersonalReadScope(ctx, scope, repo)
	if err != nil {
		teamRepoError(w, err)
		return
	}
	key := repoChoice{inst, repo}
	grant, version := read.Revisions()
	resource := fmt.Sprintf("repo/%d/%d/%d", scope.AccountID, inst, repo)
	revision := fmt.Sprintf("%d/%d", grant, version)
	h.resourceTasks(w, req, user.Workspace, user.User, resource, revision, func() error { return a.service.VerifyReadScope(ctx, read) }, func(r *PersonalRun) bool {
		existing := r.repos[key]
		return existing != nil && existing.read == read
	}, func(r *PersonalRun, selected bool) error {
		if !selected {
			delete(r.repos, key)
			return nil
		}
		if !a.service.CurrentReadScope(read, r.user, scope, repo) {
			return teamfiles.ErrDenied
		}
		if r.repos == nil {
			r.repos = make(map[repoChoice]*repoConsent)
		}
		r.repos[key] = &repoConsent{run: r, key: key, scope: scope, read: read}
		return nil
	})
}

func (r *PersonalRun) repoClaim() teamrepos.Claim {
	return teamrepos.Claim{Workspace: r.claim.Workspace, Task: r.claim.Task, Chat: r.session, Agent: r.agent, Runtime: r.claim.Runtime, Generation: r.claim.Generation}
}

// Resolve never accepts caller-supplied identity or a repository selected
// by the agent. A removal followed by re-grant creates a different handle.
func (a *TeamRepoAdapter) Resolve(ctx context.Context, claim teamrepos.Claim, op teamrepos.Operation) (teamrepos.Binding, error) {
	choice, _ := ctx.Value(repoReadKey{}).(*repoConsent)
	if choice == nil || op != teamrepos.Read || choice.run.h != a.h || choice.run.repoClaim() != claim ||
		!a.h.FeatureFlags.IsEnabled(ctx, featureflags.TeamRepos, false) {
		return teamrepos.Binding{}, teamrepos.ErrDenied
	}
	run := choice.run
	if _, err := run.validate(ctx); err != nil {
		return teamrepos.Binding{}, teamrepos.ErrDenied
	}
	m, err := a.h.getWorkspaceMember(ctx, run.user, claim.Workspace)
	if err != nil || (!isWorkspaceAdmin(m) && m.Role != "member") {
		return teamrepos.Binding{}, teamrepos.ErrDenied
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.repos[choice.key] != choice || !run.authorized() ||
		!a.service.CurrentReadScope(choice.read, run.user, choice.scope, choice.key.repository) {
		return teamrepos.Binding{}, teamrepos.ErrDenied
	}
	actor := teamrepos.Actor{Workspace: claim.Workspace, User: run.user, GitHubID: choice.scope.AccountID, Member: true, Admin: isWorkspaceAdmin(m)}
	return teamrepos.Binding{Claim: claim, Initiator: actor, Scope: choice.scope, RepositoryID: choice.key.repository, PersonalConsent: true, Operation: op}, nil
}

func (r *PersonalRun) ReadRepositoryFile(ctx context.Context, installation, repository int64, commit, path string) ([]byte, error) {
	r.mu.Lock()
	choice := r.repos[repoChoice{installation, repository}]
	r.mu.Unlock()
	if choice == nil || r.h.TeamRepos == nil {
		return nil, teamrepos.ErrDenied
	}
	return r.h.TeamRepos.service.ReadFile(context.WithValue(ctx, repoReadKey{}, choice), r.repoClaim(), repository, commit, path)
}
