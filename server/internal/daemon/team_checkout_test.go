package daemon

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Serve a real bare repository over authenticated HTTP. Both clone and the
// subsequent fetch must authenticate without persisting the read grant.
func TestTeamCheckoutGit(t *testing.T) {
	seed := createNamedDaemonTestRepo(t, "private fixture")
	root := t.TempDir()
	bare := filepath.Join(root, "sample")
	runDaemonTestGit(t, "clone", "--bare", seed, bare)
	runDaemonTestGit(t, "-C", bare, "update-server-info")
	files := http.FileServer(http.Dir(root))
	var requests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "x-access-token" || pass != "fixture-read-only" {
			http.Error(w, "denied", 403)
			return
		}
		requests.Add(1)
		files.ServeHTTP(w, r)
	}))
	defer remote.Close()
	url := remote.URL + "/sample"
	var revoked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.TaskCheckoutRequest
		if revoked.Load() || r.Method != "POST" || r.URL.Path != "/api/daemon/tasks/turn/github-checkout" || json.NewDecoder(r.Body).Decode(&req) != nil || req.RuntimeID != "runtime" || req.DispatchedAt != "generation" {
			http.NotFound(w, r)
			return
		}
		var result protocol.TaskCheckoutResponse
		switch req.URL {
		case "":
			result.URLs = []string{url}
		case url:
			if req.ProjectID != "" && (req.ProjectID != "project" || req.ResourceID != "resource") {
				http.NotFound(w, r)
				return
			}
			result.Token = "fixture-read-only"
		default:
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(result)
	}))
	defer server.Close()
	cache := repocache.New(t.TempDir(), slog.Default())
	d := &Daemon{client: NewClient(server.URL), repoCache: cache, logger: slog.Default(), workspaces: map[string]*workspaceState{"ws": {}}}
	task := Task{ID: "turn", WorkspaceID: "ws", RuntimeID: "runtime", DispatchedAt: "generation", ChatSessionID: "chat"}
	prompt := d.registerPersonalRepositories(t.Context(), task)
	if !strings.Contains(prompt, url) || strings.Contains(prompt, "fixture-read-only") || requests.Load() != 0 || d.resolveWorkspaceRepoURL("ws", "another", url) != "" {
		t.Fatal("incorrect selection or eager download")
	}
	gitCtx, cacheID, repo, err := d.prepareRepoCheckout(t.Context(), "ws", "turn", url)
	if err != nil || cacheID == "ws" || requests.Load() == 0 {
		t.Fatalf("cold checkout: %v", err)
	}
	first := requests.Load()
	out, err := cache.CreateWorktreeContext(gitCtx, repocache.WorktreeParams{WorkspaceID: cacheID, RepoURL: repo, WorkDir: t.TempDir(), TaskID: "turn", AgentName: "reviewer", IsolatedGitMetadata: true, IsolateDependencies: true})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out.Path, "identity.txt"))
	if err != nil || string(data) != "private fixture" || requests.Load() <= first {
		t.Fatalf("worktree: %v", err)
	}
	for _, dir := range []string{cache.Lookup(cacheID, url), out.Path} {
		config := runDaemonTestGit(t, "-C", dir, "config", "--local", "--list")
		if strings.Contains(strings.ToLower(config), "extraheader") || strings.Contains(config, "fixture-read-only") {
			t.Fatal("credential persisted")
		}
	}
	revoked.Store(true)
	if _, _, _, err := d.prepareRepoCheckout(t.Context(), "ws", "turn", url); err == nil {
		t.Fatal("warm cache survived revocation")
	}
	d.clearTaskRepoRefs("ws", "turn")
	if d.resolveWorkspaceRepoURL("ws", "turn", url) != "" {
		t.Fatal("grant survived task")
	}

	revoked.Store(false)
	workDir := t.TempDir()
	task.ChatSessionID = ""
	task.ProjectID = "project"
	task.Repos = []RepoData{{URL: url}}
	ref, _ := json.Marshal(map[string]any{"url": url, "shared_repository_id": 101})
	task.ProjectResources = []ProjectResourceData{{ID: "resource", ResourceType: "github_repo", ResourceRef: ref}}
	d.registerTaskRepos("ws", "turn", taskProjectRepos(task))
	defer d.clearTaskRepoRefs("ws", "turn")
	d.registerActiveRepoCheckoutTask("mat_repo_checkout_test", activeRepoCheckoutTask{WorkspaceID: "ws", TaskID: "turn", AgentID: "member-agent", AgentName: "reviewer", WorkDir: workDir, ProjectTask: true})
	body, _ := json.Marshal(map[string]string{"url": url, "workspace_id": "ws", "workdir": workDir, "task_id": "turn"})
	rec := httptest.NewRecorder()
	d.repoCheckoutHandler().ServeHTTP(rec, authorizedRepoCheckoutRequest(strings.NewReader(string(body))))
	if rec.Code != 200 {
		t.Fatalf("project checkout failed: %d %s", rec.Code, rec.Body)
	}
	data, err = os.ReadFile(filepath.Join(workDir, "sample", "identity.txt"))
	if err != nil || string(data) != "private fixture" {
		t.Fatalf("project checkout: %v", err)
	}
	if cache.Lookup("ws", url) != "" {
		t.Fatal("shared repository leaked into workspace cache")
	}
}
