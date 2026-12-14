package daemon

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
)

func (d *Daemon) prepareProjectHandoff(ctx context.Context, task Task, env *execenv.Environment, reused bool) (string, error) {
	work := task.ProjectHandoff
	if work == nil {
		return "", nil
	}
	invalid := errors.New("project handoff requires an isolated checkout of the original resource")
	if !work.Valid() || !task.StartClaimSupported || task.Agent == nil || reused || env.LocalDirectory || env.LocalWorktree != nil ||
		task.PriorWorkDir != "" || task.PriorSessionID != "" || task.IssueID == "" || env.WorkDir != filepath.Join(env.RootDir, "workdir") ||
		task.ProjectID != work.Checkout.ProjectID || len(task.ProjectResources) != 1 || task.ProjectResources[0].ID != work.Checkout.ResourceID ||
		len(task.Repos) != 1 || len(taskProjectRepos(task)) != 1 || task.Repos[0].URL != work.Checkout.URL ||
		task.Repos[0].Ref != work.Checkout.Ref || len(task.Repos[0].SparsePaths) > 0 {
		return "", invalid
	}
	cache, ok := d.repoCache.(interface {
		CreateWorktreeContext(context.Context, repocache.WorktreeParams) (*repocache.WorktreeResult, error)
	})
	if !ok {
		return "", invalid
	}
	repo, err := d.ensureRepoReady(ctx, task.WorkspaceID, task.ID, work.Checkout.URL)
	if err != nil || repo != work.Checkout.URL {
		return "", invalid
	}
	checkout, err := cache.CreateWorktreeContext(ctx, repocache.WorktreeParams{
		WorkspaceID: task.WorkspaceID, RepoURL: repo, Ref: work.Checkout.Ref, WorkDir: env.WorkDir, TaskID: task.ID,
		AgentName: task.Agent.Name, IsolatedGitMetadata: true, WorkspacesRoot: d.cfg.WorkspacesRoot,
		CoAuthoredByEnabled: d.workspaceCoAuthoredByEnabled(task.WorkspaceID),
	})
	if err != nil || filepath.Dir(checkout.Path) != env.WorkDir {
		return "", invalid
	}
	if err := repocache.RestoreProjectWork(ctx, d.repoCache.Lookup(task.WorkspaceID, repo), checkout.Path, work); err != nil {
		return "", err
	}
	return checkout.Path, nil
}
