package daemon

import (
	"net/http"
	"testing"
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
