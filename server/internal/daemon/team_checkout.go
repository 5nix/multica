package daemon

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func (d *Daemon) registerPersonalRepositories(ctx context.Context, task Task) string {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req := protocol.TaskCheckoutRequest{RuntimeID: task.RuntimeID, DispatchedAt: task.DispatchedAt}
	var list protocol.TaskCheckoutResponse
	if err := d.client.postJSON(ctx, "/api/daemon/tasks/"+task.ID+"/github-checkout", req, &list); err != nil {
		return "\n\nThe private GitHub selection could not be refreshed. Do not assume previous access."
	}
	if len(list.URLs) == 0 {
		return "\n\nNo personal GitHub repositories are selected for this turn."
	}
	repos := make([]RepoData, 0, len(list.URLs))
	for _, url := range list.URLs {
		grant := req
		grant.URL = url
		repos = append(repos, RepoData{URL: url, checkout: &grant})
	}
	d.registerTaskRepos(task.WorkspaceID, task.ID, repos)
	return "\n\nPersonal GitHub repositories selected for this private conversation, current turn only. Use `multica repo checkout <url>` on demand. You may read and edit locally. This does not grant push access. Keep them private.\n" + strings.Join(list.URLs, "\n")
}

// Refresh authorization even for a warm bare cache. Keep personal and shared
// copies separate from the workspace's normal host-authenticated checkouts.
func (d *Daemon) prepareRepoCheckout(ctx context.Context, workspace, taskID, url string) (context.Context, string, string, error) {
	canonical := d.resolveWorkspaceRepoURL(workspace, taskID, url)
	d.mu.Lock()
	var req protocol.TaskCheckoutRequest
	if ws := d.workspaces[workspace]; ws != nil {
		req = ws.taskGitHubReads[taskID][canonical]
	}
	d.mu.Unlock()
	if req.URL == "" {
		repo, err := d.ensureRepoReady(ctx, workspace, taskID, url)
		return ctx, workspace, repo, err
	}
	var result protocol.TaskCheckoutResponse
	if err := d.client.postJSON(ctx, "/api/daemon/tasks/"+taskID+"/github-checkout", req, &result); err != nil || result.Token == "" {
		return ctx, "", "", ErrRepoNotConfigured
	}
	scope := req.ResourceID
	if scope == "" {
		scope = req.RuntimeID
	}
	cacheID := fmt.Sprintf("%s-read-%x", workspace, sha256.Sum256([]byte(scope)))
	gitCtx := repocache.WithGitHubRead(ctx, canonical, result.Token)
	if d.repoCache.Lookup(cacheID, canonical) == "" {
		if err := d.syncWorkspaceReposContext(gitCtx, cacheID, []RepoData{{URL: canonical}}); err != nil {
			return ctx, "", "", fmt.Errorf("shared repository checkout unavailable")
		}
	}
	return gitCtx, cacheID, canonical, nil
}
