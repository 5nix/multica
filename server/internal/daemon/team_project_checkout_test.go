package daemon

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectCheckoutScope(t *testing.T) {
	repo := createNamedDaemonTestRepo(t, "project")
	h := newRepoCheckoutHarness(t, true)
	h.d.registerTaskRepos("ws-1", "task-2", []RepoData{{URL: repo}})
	h.d.waitBackgroundSyncs()
	if code, _, _ := h.checkout(t, repo, h.root, false); code != http.StatusBadRequest {
		t.Errorf("unrelated task checkout returned %d", code)
	}
	h.d.registerTaskRepos("ws-1", "task-1", []RepoData{{URL: repo}})
	h.d.waitBackgroundSyncs()
	h.mustCheckout(t, repo, h.root)
	h.d.clearTaskRepoRefs("ws-1", "task-1")
	if code, _, _ := h.checkout(t, repo, h.root, false); code != http.StatusBadRequest {
		t.Errorf("released task checkout returned %d", code)
	}
}

func TestTeamProjectCheckoutColdCache(t *testing.T) {
	repo := createNamedDaemonTestRepo(t, "project")
	h := newRepoCheckoutHarness(t, true)
	// Registration precedes the asynchronous clone. Checkout can win that race.
	h.d.workspaces["ws-1"].taskRepoRefs = map[string]map[string]string{"task-1": {repo: ""}}
	h.mustCheckout(t, repo, h.root)
}

func TestTeamProjectCheckoutInvalidResource(t *testing.T) {
	task := Task{Repos: []RepoData{{URL: "https://example.invalid/workspace"}}, ProjectResources: []ProjectResourceData{{ResourceType: "github_repo", ResourceRef: []byte(`{"url":""}`)}}}
	if len(taskProjectRepos(task)) != 0 {
		t.Fatal("workspace repository was given task-only authorization")
	}
}

func TestTeamProjectCheckoutDependencies(t *testing.T) {
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := createNamedDaemonTestRepo(t, "tracked dependency")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(repo, ".gitignore"), "packages/\nbuild-cache/\n")
	write(filepath.Join(repo, ".multica", "worktree.toml"), "cow = ['packages']\nshared = ['build-cache']\n")
	write(filepath.Join(repo, "go.sum"), "same lockfile")
	runDaemonTestGit(t, "-C", repo, "add", ".")
	runDaemonTestGit(t, "-C", repo, "commit", "-m", "Configure dependency directories")
	base := runDaemonTestGit(t, "-C", repo, "rev-parse", "HEAD")
	for _, tc := range []struct {
		name                                              string
		project, managed, isolated, donorProject, handoff bool
	}{
		{name: "ordinary"},
		{name: "project", project: true},
		{name: "isolated project", project: true, isolated: true},
		{name: "managed", managed: true},
		{name: "project donor", donorProject: true},
		{name: "handoff", project: true, isolated: true, handoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRepoCheckoutHarness(t, tc.isolated, repo)
			h.d.managedBuild = tc.managed
			h.d.cfg.WorkspacesRoot = t.TempDir()
			const ws = "ws-1"
			other := filepath.Join(h.d.cfg.WorkspacesRoot, ws, "earlier", "workdir")
			donor := filepath.Join(other, "repo")
			runDaemonTestGit(t, "clone", "--local", repo, donor)
			write(filepath.Join(donor, "packages", "local.txt"), "earlier task")
			if tc.donorProject {
				write(filepath.Join(other, ".multica", "project", "resources.json"), "{}")
			}
			bare := h.d.repoCache.Lookup(ws, repo)
			if bare == "" {
				t.Fatal("missing bare cache")
			}
			write(filepath.Join(bare+".shared", "build-cache", "local.txt"), "machine cache")
			var dir string
			if tc.handoff {
				ref, err := json.Marshal(RepoData{URL: repo, Ref: base})
				if err != nil {
					t.Fatal(err)
				}
				task := Task{
					ID: "task-1", WorkspaceID: ws, Agent: &AgentData{Name: "test"},
					IssueID: "issue", ProjectID: "project", StartClaimSupported: true,
					ProjectHandoff: &protocol.ProjectHandoff{Checkout: protocol.ProjectCheckout{
						ProjectID: "project", ResourceID: "resource", URL: repo, Ref: base,
					}},
					Repos:            []RepoData{{URL: repo, Ref: base}},
					ProjectResources: []ProjectResourceData{{ID: "resource", ResourceType: "github_repo", ResourceRef: ref}},
				}
				env := &execenv.Environment{RootDir: h.root, WorkDir: filepath.Join(h.root, "workdir")}
				_, err = h.d.prepareProjectHandoff(t.Context(), task, env, false)
				dir = filepath.Join(env.WorkDir, protocol.ProjectRepoDirectory(repo))
				if err != nil {
					t.Fatal(err)
				}
			} else {
				h.d.registerActiveRepoCheckoutTask("mat_repo_checkout_test", activeRepoCheckoutTask{WorkspaceID: ws, TaskID: "task-1", AgentName: "Test Agent", WorkDir: h.root, ProjectTask: tc.project})
				dir = h.mustCheckout(t, repo, h.root).Path
			}
			if got, err := os.ReadFile(filepath.Join(dir, "identity.txt")); err != nil || string(got) != "tracked dependency" {
				t.Fatal("missing Git input")
			}
			for _, name := range []string{"packages", "build-cache"} {
				path := filepath.Join(dir, name)
				if tc.managed || tc.project || (name == "packages" && tc.donorProject) {
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Errorf("unexpected dependency %s from outside task", name)
					}
				} else if _, err := os.ReadFile(filepath.Join(path, "local.txt")); err != nil {
					t.Errorf("ordinary checkout missing %s: %v", name, err)
				}
			}
		})
	}
}
