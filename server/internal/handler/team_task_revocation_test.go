package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func addFileTaskSession(t *testing.T, req *http.Request, user string) {
	t.Helper()
	cookie, err := teamRepoRequestAs(t, user, "", "", nil).Cookie(auth.AuthCookieName)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
}

func TestTeamPersonalProjectWithdrawal(t *testing.T) {
	x := newPersonalFixture(t)
	project := newPrivateProjectFixture(t).projectID
	ctx := context.WithValue(t.Context(), teamFileUserKey{}, testUserID)
	h := testHandler
	f, err := h.TeamFiles.Upload(ctx, testWorkspaceID, teamfiles.Scope{Kind: teamfiles.Project, ProjectID: project}, "input.txt", []byte("data"))
	if err != nil {
		t.Fatal(err)
	}
	run, err := h.OpenPersonalRun(ctx, x.claim, x.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	request := func(body any) *http.Request {
		method := "GET"
		if body != nil {
			method = "PUT"
		}
		req := withURLParam(newRequest(method, "/api/team/v1/files/"+f.ID+"/tasks", body), "fileId", f.ID)
		chi.RouteContext(req.Context()).URLParams.Add("taskId", x.claim.Task)
		return req
	}
	for _, token := range []string{"", refreshSessionToken(t, time.Hour, ""), refreshSessionToken(t, -time.Minute, "sid")} {
		req := request(nil)
		if token != "" {
			req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: token})
		}
		testutil.Call(t, h.TeamFileTasks, req).Want(403)
	}
	call := func(body any) *testutil.Response {
		req := request(body)
		addFileTaskSession(t, req, testUserID)
		return testutil.Call(t, h.TeamFileTasks, req)
	}
	version := func(selected bool) string {
		var out struct{ Tasks []fileTaskOption }
		call(nil).Want(200).JSON(&out)
		if len(out.Tasks) != 1 || out.Tasks[0].Selected != selected {
			t.Fatal("incorrect file selection")
		}
		return out.Tasks[0].Version
	}
	change := func(v string, selected bool) *testutil.Response {
		return call(map[string]any{"expected_user_id": testUserID, "version": v, "selected": selected})
	}
	deny := func() {
		if data, err := run.ReadFile(ctx, f.ID); err == nil || len(data) > 0 {
			t.Fatal("lost project access did not retire the selection")
		}
	}
	change(version(false), true).Want(204)
	old := version(true)
	removeProjectMemberRow(t, project, testUserID)
	withdrawal := map[string]any{"expected_user_id": testUserID, "version": old, "selected": false}
	testutil.Call(t, h.TeamFileTasks, request(withdrawal)).Want(403)
	wrongWorkspace := request(withdrawal)
	addFileTaskSession(t, wrongWorkspace, testUserID)
	wrongWorkspace.Header.Set("X-Workspace-ID", project)
	testutil.Call(t, h.TeamFileTasks, wrongWorkspace).Want(409)
	call(nil).Want(404)
	change(old, false).Want(204)
	addProjectMemberRow(t, project, testUserID)
	deny()
	if _, err = h.TeamFiles.Restore(run.fileContext(ctx), testWorkspaceID, x.claim.Task, f.ID); err == nil {
		t.Fatal("restored withdrawn grant")
	}
	change(version(false), true).Want(204)
	change(old, false).Want(409)
	if data, err := run.ReadFile(ctx, f.ID); err != nil || string(data) != "data" {
		t.Fatal("stale withdrawal removed new choice")
	}
	removeProjectMemberRow(t, project, testUserID)
	deny()
	addProjectMemberRow(t, project, testUserID)
	deny()
}

func TestTeamPersonalGuestRepoWithdrawal(t *testing.T) {
	f := newPersonalFixture(t)
	h := testHandler
	withFeatureFlag(t, h, featureflags.TeamRepos, true)
	p := &personalRepoRemote{repoSettingsProvider: &repoSettingsProvider{t: t, status: 200}}
	principal := teamrepos.Principal{Scope: teamrepos.Scope{Workspace: testWorkspaceID, Source: teamrepos.Personal, AccountID: 11, InstallationID: 1}, User: testUserID}
	catalog, err := teamrepos.NewGitHubCatalog([]teamrepos.GitHubRegistration{{Principal: principal, Account: "sample", AppID: 7}}, p, p)
	if err != nil {
		t.Fatal(err)
	}
	old := h.TeamRepos
	if err = h.OpenTeamRepoCatalog(catalog, t.TempDir()+"/policies"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.TeamRepos.Close(); h.TeamRepos = old })
	run, err := h.OpenPersonalRun(t.Context(), f.claim, f.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	testutil.Call(t, h.TeamRepoRequest, teamRepoRequestAs(t, testUserID, "1", "", map[string]any{"version": 0, "change": "select", "ids": []int{101}})).Want(204)
	call := func(body any) *testutil.Response {
		req := teamRepoRequestAs(t, testUserID, "1", "?repository_id=101", body)
		chi.RouteContext(req.Context()).URLParams.Add("taskId", f.claim.Task)
		return testutil.Call(t, h.TeamRepoTasks, req)
	}
	version := func() string {
		var out struct{ Tasks []fileTaskOption }
		call(nil).Want(200).JSON(&out)
		if len(out.Tasks) != 1 {
			t.Fatal("missing task")
		}
		return out.Tasks[0].Version
	}
	change := func(v string, selected bool) *testutil.Response {
		return call(map[string]any{"expected_user_id": testUserID, "version": v, "selected": selected})
	}
	role := func(role string) {
		dbfx.Exec(t, "UPDATE member SET role=$1 WHERE workspace_id=$2 AND user_id=$3", role, testWorkspaceID, testUserID)
	}
	defer role(f.chat.member.Role)
	deny := func() {
		if data, err := run.ReadRepositoryFile(t.Context(), 1, 101, personalCommit, "sample"); err == nil || len(data) > 0 {
			t.Fatal("repository consent revived")
		}
	}
	change(version(), true).Want(204)
	v := version()
	p.onBlob = func() {
		p.onBlob = nil
		change(v, false).Want(204)
		change(version(), true).Want(204)
	}
	deny()
	change(v, false).Want(409)
	if data, err := run.ReadRepositoryFile(t.Context(), 1, 101, personalCommit, "sample"); err != nil || string(data) != "hello\n" {
		t.Fatal("in-flight read retired new consent")
	}
	v = version()
	role("guest")
	count := p.calls
	call(nil).Want(403)
	change(v, false).Want(204)
	if count != p.calls {
		t.Fatal("contacted provider on withdrawal")
	}
	role(f.chat.member.Role)
	deny()
	if run.CheckAccess(t.Context()) == nil {
		t.Fatal("restoring membership revived the previous run")
	}
	// A fresh controller admission and explicit consent are both required.
	run, err = h.OpenPersonalRun(t.Context(), f.claim, f.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	deny()
	change(version(), true).Want(204)
	role("guest")
	deny()
	role(f.chat.member.Role)
	deny()
}
