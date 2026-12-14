package handler

import (
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const boardRepoURL = "https://github.com/example/shared-board"

func boardGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func linkBoardRepository(t *testing.T, project string) string {
	t.Helper()
	base, _ := linkBoardOrigin(t, project)
	return base
}

func linkBoardOrigin(t *testing.T, project string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	boardGit(t, dir, "init", "-b", "main")
	commit := func(text string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte(text+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		boardGit(t, dir, "add", "work.txt")
		boardGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=test@example.invalid", "commit", "-m", text)
		return boardGit(t, dir, "rev-parse", "HEAD")
	}
	// A repository-local dependency must come from the pinned tree on every worker.
	if err := os.WriteFile(filepath.Join(dir, "format.awk"), []byte(`{printf "%s\\n",$0}`), 0600); err != nil {
		t.Fatal(err)
	}
	boardGit(t, dir, "add", "format.awk")
	base := commit("shared base")
	boardGit(t, dir, "rm", "format.awk")
	commit("different default")
	bare := filepath.Join(t.TempDir(), "board.git")
	boardGit(t, dir, "clone", "--bare", dir, bare)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+bare+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", boardRepoURL)

	req := newRequest(http.MethodPost, "/api/projects/"+project+"/resources", map[string]any{
		"resource_type": "github_repo", "resource_ref": map[string]string{"url": boardRepoURL, "ref": base},
	})
	testutil.Call(t, testHandler.CreateProjectResource, withURLParam(req, "id", project)).Want(http.StatusCreated)
	dbfx.Cleanup(t, "DELETE FROM project_resource WHERE project_id=$1", project)
	return base, bare
}

func boardCheckout(t *testing.T, got AgentTaskResponse, base string) func() string {
	t.Helper()
	return cachedBoardCheckout(t, got, base, repocache.New(t.TempDir(), slog.Default()))
}

func cachedBoardCheckout(t *testing.T, got AgentTaskResponse, base string, cache *repocache.Cache) func() string {
	t.Helper()
	repo := got.Repos[0]
	if err := cache.SyncContext(t.Context(), got.WorkspaceID, []repocache.RepoInfo{{URL: repo.URL}}); err != nil {
		t.Fatal(err)
	}
	params := repocache.WorktreeParams{WorkspaceID: got.WorkspaceID, RepoURL: repo.URL, Ref: repo.Ref, WorkDir: t.TempDir(), TaskID: got.ID, AgentName: got.Agent.Name, IsolatedGitMetadata: true}
	return func() string {
		t.Helper()
		result, err := cache.CreateWorktreeContext(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		if head := boardGit(t, result.Path, "rev-parse", "HEAD"); head != base {
			t.Fatalf("checked out %s, want %s", head, base)
		}
		return result.Path
	}
}

func TestTeamBoardCheckout(t *testing.T) {
	f := newFallbackChat(t, true)
	f.capabilities = "task-scoped-repos-v1"
	f.recoverPrimary(t)
	project := dbfx.Project(t, "Shared code")
	base := linkBoardRepository(t, project)
	issue := createIssueForTest(t, map[string]any{"title": "Edit shared code", "status": "todo", "project_id": project})
	dbfx.Cleanup(t, "DELETE FROM comment WHERE issue_id=$1", issue.ID)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
	post := func(author, text, turn string) CommentResponse {
		t.Helper()
		body := map[string]any{"content": agentMention("Agent", f.agent) + " " + text}
		if turn != "" {
			body["steer_task_ids"] = []string{turn}
		}
		req := newRequestAs(author, http.MethodPost, "/api/issues/"+issue.ID+"/comments", body)
		var out CommentResponse
		testutil.Call(t, testHandler.CreateComment, withURLParam(req, "id", issue.ID)).Want(http.StatusCreated).JSON(&out)
		return out
	}
	first := post(testUserID, "edit work.txt", "")
	task := nativeFallbackTask{issue: issue.ID}
	dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE issue_id=$1 AND trigger_comment_id=$2 AND runtime_id=$3", issue.ID, first.ID, f.primary.RuntimeID).Scan(&task.id)
	dbfx.Exec(t, "UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
	got := f.deliver(t, task, f.backup, true)
	if got.ProjectID != project || len(got.Repos) != 1 || got.Repos[0].URL != boardRepoURL || got.Repos[0].Ref != base {
		t.Fatalf("incorrect project claim: %s %+v", got.ProjectID, got.Repos)
	}
	dbfx.Cleanup(t, "DELETE FROM task_supplement_capability WHERE task_id=$1", task.id)
	dbfx.Cleanup(t, "DELETE FROM task_supplement WHERE task_id=$1", task.id)
	req := newOwnerDaemonRequest(http.MethodPost, "/start", map[string]any{"runtime_id": got.RuntimeID, "dispatched_at": got.DispatchedAt, "capabilities": []string{protocol.DaemonCapabilityTaskSupplementV1}})
	var started AgentTaskResponse
	testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", task.id)).Want(http.StatusOK).JSON(&started)
	if started.SupplementCapability != protocol.DaemonCapabilityTaskSupplementV1 {
		t.Fatal("supplement support not negotiated")
	}
	checkout := boardCheckout(t, got, base)
	dir := checkout()
	path := filepath.Join(dir, "work.txt")
	if err := os.WriteFile(path, []byte("first edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.recoverPrimary(t)
	second := post(uuidToString(f.member.UserID), "keep the first edit", task.id)
	if len(second.Supplements) != 1 || second.Supplements[0].TaskID != task.id || taskCountFor(t, issue.ID, f.agent) != 1 {
		t.Fatal("expected one continuing task")
	}
	next := claimSupplement(t, ownerClaimRequest(task.id, map[string]any{}))
	if next["comment_id"] != second.ID {
		t.Fatalf("wrong supplement: %v", next["comment_id"])
	}
	if len(claimSupplement(t, ownerClaimRequest(task.id, map[string]any{}))) != 0 {
		t.Fatal("duplicate supplement")
	}
	if checkout() != dir {
		t.Fatal("lost task checkout")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "first edit\n" {
		t.Fatal("lost first edit", err)
	}
	if err := os.WriteFile(path, append(data, "peer edit\n"...), 0600); err != nil {
		t.Fatal(err)
	}
	diff := boardGit(t, dir, "diff", "--", "work.txt")
	if !strings.Contains(diff, "-shared base\n+first edit\n+peer edit") {
		t.Fatal(diff)
	}
	t.Logf("backup checked out %s and kept both edits after primary recovery", base)
}
