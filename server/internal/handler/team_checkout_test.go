package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamCheckout(t *testing.T) {
	f := newFallbackChat(t, true)
	other := newFallbackChat(t, true)
	projectChat := newFallbackChat(t, true)
	board := newFallbackChat(t, true)
	readonlyChat := newFallbackChat(t, true)
	owner := testUserID
	dbfx.Exec(t, `UPDATE "user" SET github_user_id=11,github_login='sample' WHERE id=$1`, owner)
	dbfx.Cleanup(t, `UPDATE "user" SET github_user_id=NULL,github_login=NULL WHERE id=$1`, owner)
	reg := teamrepos.GitHubRegistration{Principal: teamrepos.Principal{Scope: teamrepos.Scope{Workspace: testWorkspaceID, Source: teamrepos.Personal, AccountID: 11, InstallationID: 1}, User: owner}, Account: "sample", AppID: 7}
	provider := &repoSettingsProvider{t: t, status: 200}
	regs := []teamrepos.GitHubRegistration{reg}
	catalog, err := teamrepos.NewGitHubCatalog(regs, provider, provider)
	if err != nil {
		t.Fatal(err)
	}
	old := testHandler.TeamRepos
	if err = testHandler.OpenTeamRepoCatalog(catalog, t.TempDir()+"/policies"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testHandler.TeamRepos.Close(); testHandler.TeamRepos = old })
	if err = testHandler.TeamRepos.EnablePersonalGitHub(regs, &personalGrantStub{connected: regs}, "client", "https://example.invalid/auth/team-github"); err != nil {
		t.Fatal(err)
	}
	withFeatureFlag(t, testHandler, featureflags.TeamRepos, true)
	key, _ := generateTestRSAKeyPEM(t)
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(key))
	t.Setenv("GITHUB_APP_ID", "7")
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Repositories []string
			Permissions  map[string]string
		}
		if r.Method != "POST" || r.URL.Path != "/app/installations/1/access_tokens" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Repositories) != 1 || body.Repositories[0] != "first" || (body.Permissions["contents"] != "read" && body.Permissions["contents"] != "write") || body.Permissions["metadata"] != "read" || (len(body.Permissions) != 2 && (len(body.Permissions) != 3 || body.Permissions["pull_requests"] != "write" || body.Permissions["contents"] != "write")) {
			t.Error("expected single repository access")
			http.Error(w, "denied", 403)
			return
		}
		w.WriteHeader(201)
		if body.Permissions["pull_requests"] == "write" {
			w.Write([]byte(`{"token":"task-pr","repositories":[` + personalRepoJSON + `]}`))
			return
		}
		if body.Permissions["contents"] == "write" {
			w.Write([]byte(`{"token":"branch-only","repositories":[` + personalRepoJSON + `]}`))
			return
		}
		w.Write([]byte(`{"token":"installation-only","repositories":[` + personalRepoJSON + `]}`))
	}))
	defer github.Close()
	base := githubAPIBase
	githubAPIBase = github.URL
	t.Cleanup(func() { githubAPIBase = base })
	choose := func(version int, ids []int) {
		testutil.Call(t, testHandler.TeamRepoRequest, teamRepoRequestAs(t, owner, "1", "", map[string]any{"change": "select", "version": version, "ids": ids})).Want(204)
	}
	choose(0, []int{101})
	const url = "https://github.com/sample/First"
	project := dbfx.Project(t, "Shared")
	attach := func(user string, status int, allow bool) ProjectResourceResponse {
		r := teamRepoRequestAs(t, user, "", "", map[string]any{"resource_type": "github_repo", "personal_repository_id": 101, "personal_branch_push": allow, "resource_ref": map[string]string{"url": url}})
		r.Method = "POST"
		var response ProjectResourceResponse
		result := testutil.Call(t, testHandler.CreateProjectResource, withURLParam(r, "id", project)).Want(status)
		if status == 201 {
			result.JSON(&response)
			dbfx.Cleanup(t, "DELETE FROM project_resource WHERE id=$1", response.ID)
		}
		return response
	}
	attach(uuidToString(other.member.UserID), 404, true)
	resource := attach(owner, 201, false)
	run := func(f fallbackChatFixture, project string) (string, protocol.TaskCheckoutRequest) {
		var task nativeFallbackTask
		f.recoverPrimary(t)
		if project != "" {
			task = startProjectEntry(t, &f, "chat", project, false).nativeFallbackTask
		} else {
			task = f.send(t, entryMessage, f.primary)
		}
		claim := f.claim(t, task, f.primary, false, entryMessage)
		if claim.PersonalRepositories != (uuidToString(f.member.UserID) == owner && project == "") {
			t.Fatalf("wrong chat scope: personal=%v", claim.PersonalRepositories)
		}
		startGenerationTask(t, task, f.primary.RuntimeID, *claim.DispatchedAt)
		req := protocol.TaskCheckoutRequest{RuntimeID: f.primary.RuntimeID, DispatchedAt: *claim.DispatchedAt, ProjectID: project}
		if project != "" {
			var ref sharedGitHubRef
			if len(claim.ProjectResources) != 1 || json.Unmarshal(claim.ProjectResources[0].ResourceRef, &ref) != nil || ref.RepositoryID != 101 {
				t.Fatal("missing explicit share on actual claim")
			}
			req.ResourceID = resource.ID
			req.URL = url
		}
		return task.id, req
	}
	read := func(task string, req protocol.TaskCheckoutRequest, status int) protocol.TaskCheckoutResponse {
		t.Helper()
		r := newOwnerDaemonRequest("POST", "/api/daemon/tasks/"+task+"/github-checkout", req)
		result := testutil.Call(t, testHandler.TaskGitHubCheckout, withURLParam(r, "taskId", task)).Want(status)
		var out protocol.TaskCheckoutResponse
		if status == 200 {
			result.JSON(&out)
		}
		return out
	}
	push := func(task string, req protocol.TaskCheckoutRequest, status int) {
		req.Push = true
		out := read(task, req, status)
		if status == 200 && (out.Token != "branch-only" || out.Branch != "multica/"+task) {
			t.Fatal("missing task branch")
		}
	}
	publish := func(task string, req protocol.TaskCheckoutRequest, mode protocol.PublishMode, status int) {
		t.Helper()
		req.Push, req.PublishMode = true, mode
		out := read(task, req, status)
		branch, token := "multica/"+task, "branch-only"
		if mode == protocol.PublishMain {
			branch = "main"
		}
		if mode.NeedsPR() {
			token = "task-pr"
		}
		if status == 200 && (out.Token != token || out.Branch != branch || out.PublishMode != mode) {
			t.Fatalf("wrong destination or permissions for %s", mode)
		}
	}
	peer, peerReq := run(other, "")
	read(peer, peerReq, 404)
	peerReq.URL = url
	push(peer, peerReq, 404)
	f.member, err = testHandler.getWorkspaceMember(t.Context(), owner, testWorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, "UPDATE chat_session SET creator_id=$1 WHERE id=$2", owner, f.session)
	dm, dmReq := run(f, "")
	if list := read(dm, dmReq, 200); len(list.URLs) != 1 || list.URLs[0] != url || list.Token != "" {
		t.Fatal("private selection not delivered")
	}
	dmReq.URL = url
	if read(dm, dmReq, 200).Token != "installation-only" {
		t.Fatal("missing read grant")
	}
	push(dm, dmReq, 200)
	publish(dm, dmReq, "pr", 200)
	publish(dm, dmReq, "main", 200)
	publish(dm, dmReq, "merge", 200)
	publish(dm, dmReq, "other", 400)
	stale := dmReq
	stale.DispatchedAt = "old"
	push(dm, stale, 404)
	restricted, restrictedReq := run(readonlyChat, project)
	read(restricted, restrictedReq, 200)
	push(restricted, restrictedReq, 404)
	dbfx.Exec(t, "DELETE FROM project_resource WHERE id=$1", resource.ID)
	resource = attach(owner, 201, true)
	push(restricted, restrictedReq, 404)
	shared, projectReq := run(projectChat, project)
	push(shared, projectReq, 200)
	choose(1, []int{})
	read(dm, dmReq, 404)
	push(dm, dmReq, 404)
	if read(shared, projectReq, 200).Token != "installation-only" {
		t.Fatal("missing project grant")
	}
	board.recoverPrimary(t)
	var issue IssueResponse
	r := newRequestAs(uuidToString(board.member.UserID), "POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title": "Read the shared repository", "status": "todo", "allow_duplicate": true, "project_id": project, "assignee_type": "agent", "assignee_id": board.agent,
	})
	testutil.Call(t, testHandler.CreateIssue, r).Want(201).JSON(&issue)
	dbfx.Cleanup(t, "DELETE FROM issue WHERE id=$1", issue.ID)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
	task := nativeFallbackTask{issue: issue.ID}
	dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE issue_id=$1 AND status='queued'", issue.ID).Scan(&task.id)
	claim := board.deliver(t, task, board.primary, true)
	if claim.ProjectID != project || claim.PersonalRepositories || len(claim.Repos) != 1 || claim.Repos[0].URL != url {
		t.Fatal("unexpected board claim")
	}
	startGenerationTask(t, task, claim.RuntimeID, *claim.DispatchedAt)
	boardReq := projectReq
	boardReq.RuntimeID = claim.RuntimeID
	boardReq.DispatchedAt = *claim.DispatchedAt
	if read(task.id, boardReq, 200).Token != "installation-only" {
		t.Fatal("board read access missing")
	}
	push(task.id, boardReq, 200)
	update := func(user string, input map[string]any, status int) {
		t.Helper()
		r := teamRepoRequestAs(t, user, "", "", input)
		r.Method = "PUT"
		testutil.Call(t, testHandler.UpdateProjectResource, withURLParams(r, "id", project, "resourceId", resource.ID)).Want(status)
	}
	change := func(user, mode string, status int) {
		t.Helper()
		update(user, map[string]any{"personal_publish_mode": mode}, status)
	}
	member := uuidToString(board.member.UserID)
	change(member, "main", 403)
	change(owner, "merge", 400)
	update(member, map[string]any{"resource_ref": map[string]any{"url": url, "shared_publish_mode": "main"}}, 200)
	publish(task.id, boardReq, "main", 404)
	publish(task.id, boardReq, "pr", 404)
	change(owner, "pr", 200)
	publish(task.id, boardReq, "pr", 200)
	publish(task.id, boardReq, "main", 404)
	publish(task.id, boardReq, "merge", 404)
	change(owner, "main", 200)
	publish(task.id, boardReq, "main", 200)
	publish(task.id, boardReq, "merge", 200)
	publish(task.id, boardReq, "pr", 200)
	change(owner, "local", 200)
	publish(task.id, boardReq, "main", 404)
	push(task.id, boardReq, 404)
	read(task.id, boardReq, 200)
	dbfx.Exec(t, "DELETE FROM project_resource WHERE id=$1", resource.ID)
	push(task.id, boardReq, 404)
	push(shared, projectReq, 404)
	read(task.id, boardReq, 404)
	read(shared, projectReq, 404)
}
