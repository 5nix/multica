package daemon

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamBranchPush(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	seed := createNamedDaemonTestRepo(t, "before")
	root := t.TempDir()
	bare := filepath.Join(root, "sample")
	runDaemonTestGit(t, "clone", "--bare", seed, bare)
	runDaemonTestGit(t, "-C", bare, "config", "http.receivepack", "true")
	backend := cgi.Handler{Path: git, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	var writes atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		push := strings.HasSuffix(r.URL.Path, "/git-receive-pack") || r.URL.Query().Get("service") == "git-receive-pack"
		if !ok || user != "x-access-token" || (pass != "fixture-write" && (pass != "fixture-read" || push)) {
			http.Error(w, "denied", 403)
			return
		}
		if push && r.Method == "POST" {
			writes.Add(1)
		}
		backend.ServeHTTP(w, r)
	}))
	defer remote.Close()
	url := remote.URL + "/sample"
	for _, source := range []string{"private", "project"} {
		t.Run(source, func(t *testing.T) {
			id := "01234567-89ab-4cde-9012-3456789abcde"
			if source == "project" {
				id = "01234567-89ab-4cde-9012-3456789abcdf"
			}
			branch := "multica/" + id
			var revoked atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req protocol.TaskCheckoutRequest
				if revoked.Load() || r.URL.Path != "/api/daemon/tasks/"+id+"/github-checkout" || json.NewDecoder(r.Body).Decode(&req) != nil || req.RuntimeID != "runtime" || req.DispatchedAt != "generation" || (source == "project") != (req.ProjectID == "project" && req.ResourceID == "resource") {
					http.Error(w, "denied", 403)
					return
				}
				var out protocol.TaskCheckoutResponse
				switch {
				case req.URL == "" && !req.Push && source == "private":
					out.URLs = []string{url}
				case req.URL == url && req.Push:
					out.Token = "fixture-write"
					out.Branch = branch
				case req.URL == url:
					out.Token = "fixture-read"
				default:
					http.Error(w, "denied", 403)
					return
				}
				json.NewEncoder(w).Encode(out)
			}))
			defer server.Close()
			d := &Daemon{client: NewClient(server.URL), repoCache: repocache.New(t.TempDir(), slog.Default()), logger: slog.Default(), workspaces: map[string]*workspaceState{"ws": {}}}
			task := Task{ID: id, WorkspaceID: "ws", RuntimeID: "runtime", DispatchedAt: "generation"}
			var prompt string
			if source == "private" {
				task.ChatSessionID = "chat"
				prompt = d.registerPersonalRepositories(t.Context(), task)
			} else {
				task.ProjectID = "project"
				task.Repos = []RepoData{{URL: url}}
				ref, _ := json.Marshal(map[string]any{"url": url, "shared_repository_id": 101, "shared_branch_push": true})
				task.ProjectResources = []ProjectResourceData{{ID: "resource", ResourceType: "github_repo", ResourceRef: ref}}
				d.registerTaskRepos("ws", id, taskProjectRepos(task))
				prompt = projectPushPrompt(task)
			}
			if !strings.Contains(prompt, "multica repo push") || !strings.Contains(prompt, url) {
				t.Fatal("missing instructions")
			}
			work := t.TempDir()
			d.registerActiveRepoCheckoutTask("mat_repo_checkout_test", activeRepoCheckoutTask{WorkspaceID: "ws", TaskID: id, AgentName: "reviewer", WorkDir: work, ProjectTask: source == "project"})
			request := func(dir string) *http.Request {
				data, _ := json.Marshal(map[string]string{"url": url, "workdir": dir, "task_id": id, "workspace_id": "ws"})
				return authorizedRepoCheckoutRequest(strings.NewReader(string(data)))
			}
			rec := httptest.NewRecorder()
			d.repoCheckoutHandler().ServeHTTP(rec, request(work))
			if rec.Code != 200 {
				t.Fatalf("checkout %d %s", rec.Code, rec.Body)
			}
			dir := filepath.Join(work, "sample")
			push := func(dir string, status int) string {
				t.Helper()
				rec := httptest.NewRecorder()
				d.repoPushHandler(rec, request(dir))
				if rec.Code != status || strings.Contains(rec.Body.String(), "fixture-write") {
					t.Fatalf("push %d %s", rec.Code, rec.Body)
				}
				return rec.Body.String()
			}
			push(work, 400)
			push(seed, 403)
			runDaemonTestGit(t, "-C", dir, "remote", "set-url", "--push", "origin", "https://example.invalid/wrong")
			if err := os.WriteFile(filepath.Join(dir, ".git", "hooks", "pre-push"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
				t.Fatal(err)
			}
			for _, change := range []string{"edit", "follow-up"} {
				if err := os.WriteFile(filepath.Join(dir, "identity.txt"), []byte(change), 0644); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command("git", "-C", dir, "commit", "-am", change).CombinedOutput(); err != nil {
					t.Fatalf("commit without host configuration: %s %v", out, err)
				}
				sha := runDaemonTestGit(t, "-C", dir, "rev-parse", "HEAD")
				result := push(dir, 200)
				if !strings.Contains(result, branch) || !strings.Contains(result, sha) || runDaemonTestGit(t, "-C", bare, "show", branch+":identity.txt") != change || runDaemonTestGit(t, "-C", bare, "rev-parse", branch) != sha {
					t.Fatal("remote did not receive committed contents")
				}
				count := writes.Load()
				push(dir, 200)
				if writes.Load() != count {
					t.Fatal("duplicate push")
				}
			}
			if runDaemonTestGit(t, "-C", bare, "show", "main:identity.txt") != "before" {
				t.Fatal("changed main")
			}
			revoked.Store(true)
			push(dir, 403)
		})
	}
}
