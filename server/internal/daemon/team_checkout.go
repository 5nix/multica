package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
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
	return "\n\nPersonal GitHub repositories selected for this private conversation, current turn only. Use `multica repo checkout <url>` on demand. Keep them private.\n" + strings.Join(list.URLs, "\n") + taskPushPrompt
}

const publishInstructions = "\nEdit the checkout and commit intended files with git. Only when the user asks to publish, run `multica repo push <url> --mode <mode>` from that checkout root instead of git push. Use the listed default unless the user specifies a permitted mode. branch publishes an independent task branch. pr opens or updates a PR into main. main directly fast-forwards main. merge opens and merges this task's PR into main only on explicit request. For pr or merge add --title with a short summary. Report the returned link and commit. If declined, report why without trying a different destination."

const taskPushPrompt = publishInstructions + "\nPrivate chat default: branch. Allowed: branch, pr, main, merge. Never publish directly to main or merge without an explicit request."

func projectPushPrompt(task Task) string {
	var urls []string
	for _, resource := range task.ProjectResources {
		var ref struct {
			URL        string               `json:"url"`
			SharedID   int64                `json:"shared_repository_id"`
			BranchPush bool                 `json:"shared_branch_push"`
			Mode       protocol.PublishMode `json:"shared_publish_mode"`
		}
		if resource.ResourceType != "github_repo" || json.Unmarshal(resource.ResourceRef, &ref) != nil || ref.SharedID <= 0 {
			continue
		}
		if ref.Mode == "" && ref.BranchPush {
			ref.Mode = protocol.PublishBranch
		}
		var modes []string
		for _, action := range []protocol.PublishMode{protocol.PublishBranch, protocol.PublishPR, protocol.PublishMain, protocol.PublishMerge} {
			if ref.Mode.Allows(action) {
				modes = append(modes, string(action))
			}
		}
		if len(modes) > 0 {
			urls = append(urls, fmt.Sprintf("%s (default: %s; allowed: %s)", ref.URL, ref.Mode, strings.Join(modes, ", ")))
		}
	}
	if len(urls) == 0 {
		return ""
	}
	return "\n\nProject GitHub publishing:\n" + strings.Join(urls, "\n") + publishInstructions
}

func (d *Daemon) taskCheckoutGrant(workspace, taskID, url string) protocol.TaskCheckoutRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ws := d.workspaces[workspace]; ws != nil {
		return ws.taskGitHubReads[taskID][url]
	}
	return protocol.TaskCheckoutRequest{}
}

func taskCheckoutCacheID(workspace string, req protocol.TaskCheckoutRequest) string {
	scope := req.ResourceID
	if scope == "" {
		scope = req.RuntimeID
	}
	return fmt.Sprintf("%s-read-%x", workspace, sha256.Sum256([]byte(scope)))
}

// Refresh authorization even for a warm bare cache. Keep personal and shared
// copies separate from the workspace's normal host-authenticated checkouts.
func (d *Daemon) prepareRepoCheckout(ctx context.Context, workspace, taskID, url string) (context.Context, string, string, error) {
	canonical := d.resolveWorkspaceRepoURL(workspace, taskID, url)
	req := d.taskCheckoutGrant(workspace, taskID, canonical)
	if req.URL == "" {
		repo, err := d.ensureRepoReady(ctx, workspace, taskID, url)
		return ctx, workspace, repo, err
	}
	var result protocol.TaskCheckoutResponse
	if err := d.client.postJSON(ctx, "/api/daemon/tasks/"+taskID+"/github-checkout", req, &result); err != nil || result.Token == "" {
		return ctx, "", "", ErrRepoNotConfigured
	}
	cacheID := taskCheckoutCacheID(workspace, req)
	gitCtx := repocache.WithGitHubRead(ctx, canonical, result.Token)
	if d.repoCache.Lookup(cacheID, canonical) == "" {
		if err := d.syncWorkspaceReposContext(gitCtx, cacheID, []RepoData{{URL: canonical}}); err != nil {
			return ctx, "", "", fmt.Errorf("shared repository checkout unavailable")
		}
	}
	return gitCtx, cacheID, canonical, nil
}

// The CLI never supplies a refspec, a remote destination or Git credentials.
// A fresh grant is required even if the checkout predates the current turn.
func (d *Daemon) repoPushHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	task, auth := d.activeRepoCheckoutTask(r)
	if auth != repoCheckoutAuthOK {
		d.writeRepoCheckoutAuthError(w, auth)
		return
	}
	var input struct {
		URL     string               `json:"url"`
		WorkDir string               `json:"workdir"`
		Mode    protocol.PublishMode `json:"mode"`
		Title   string               `json:"title"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&input) != nil || input.WorkDir == "" || input.URL == "" {
		http.Error(w, "repository URL and checkout path required", 400)
		return
	}
	input.Title = strings.TrimSpace(input.Title)
	if !protocol.PublishMain.Allows(input.Mode) || (input.Title != "" && (!input.Mode.NeedsPR() || strings.ContainsAny(input.Title, "\r\n") || len([]rune(input.Title)) > 256)) {
		http.Error(w, "invalid publishing mode or PR title", 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Minute)
	defer cancel()
	req := d.taskCheckoutGrant(task.WorkspaceID, task.TaskID, input.URL)
	_, dir, err := resolveRepoCheckoutWorkDir(task.WorkDir, input.WorkDir)
	if err != nil || req.URL == "" || d.repoCache == nil || d.client == nil {
		http.Error(w, "an active personal or shared project checkout is required", 403)
		return
	}
	bare := d.repoCache.Lookup(taskCheckoutCacheID(task.WorkspaceID, req), req.URL)
	if bare == "" || !repocache.CheckoutBelongsTo(ctx, bare, dir) {
		http.Error(w, "run multica repo push from the matching repository root", 400)
		return
	}
	req.Push = true
	req.PublishMode = input.Mode
	expected := "multica/" + task.TaskID
	if input.Mode == protocol.PublishMain {
		expected = "main"
	}
	var grant protocol.TaskCheckoutResponse
	err = d.client.postJSON(ctx, "/api/daemon/tasks/"+task.TaskID+"/github-checkout", req, &grant)
	if grant.Token != "" && strings.HasPrefix(req.URL, "https://github.com/") {
		defer revokeTaskPushGrant(grant.Token)
	}
	if err != nil || grant.Token == "" || grant.Branch != expected || grant.PublishMode != input.Mode {
		http.Error(w, "publication unavailable; check the project's publish mode, repository selection and GitHub App permissions", 403)
		return
	}
	var sha string
	if input.Mode == protocol.PublishMain {
		sha, err = repocache.PushMain(ctx, dir, req.URL, grant.Token)
	} else {
		sha, err = repocache.PushTaskBranch(ctx, dir, req.URL, grant.Branch, grant.Token)
	}
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	link := req.URL + "/tree/" + grant.Branch
	if input.Mode.NeedsPR() {
		pr, err := publishTaskPR(ctx, nil, req.URL, grant.Branch, sha, grant.Token, input.Title, input.Mode == protocol.PublishMerge)
		if pr != "" {
			link = pr
		}
		if err != nil {
			http.Error(w, fmt.Sprintf("pushed %s to %s; %s", sha, link, err), 502)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"branch": grant.Branch, "commit": sha, "url": link, "merged": input.Mode == protocol.PublishMerge})
}

// Revoke a single-use grant even on cancellation. GitHub also expires the
// installation token if the worker loses connectivity during cleanup.
func revokeTaskPushGrant(token string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "https://api.github.com/installation/token", nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if res, err := client.Do(req); err == nil {
		res.Body.Close()
	}
}
