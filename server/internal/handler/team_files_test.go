package handler

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamFilesWorkspaceBoundaries(t *testing.T) {
	f := newPrivateProjectFixture(t)
	dir := filepath.Join(t.TempDir(), "private")
	old := testHandler.TeamFiles
	if err := testHandler.OpenTeamFiles(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testHandler.TeamFiles.Close(); testHandler.TeamFiles = old })
	const base = "/api/team/v1/files"
	call := func(user, method, id, query string, body any) *testutil.Response {
		t.Helper()
		r := newRequestAs(user, method, base+query, body)
		if method == "POST" {
			var b bytes.Buffer
			form := multipart.NewWriter(&b)
			part, err := form.CreateFormFile("file", "记录.txt")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = io.WriteString(part, "sample contents"); err != nil {
				t.Fatal(err)
			}
			if err = form.Close(); err != nil {
				t.Fatal(err)
			}
			r.Header.Set("Content-Type", form.FormDataContentType())
			r.Body = io.NopCloser(&b)
		}
		return testutil.Call(t, testHandler.TeamFileRequest, withURLParam(r, "fileId", id))
	}
	withFeatureFlag(t, testHandler, featureflags.TeamFiles, false)
	call(f.insider, "GET", "", "?kind=personal", nil).Want(404)
	withFeatureFlag(t, testHandler, featureflags.TeamFiles, true)
	var personal teamfiles.File
	call(f.insider, "POST", "", "?kind=personal", nil).Want(201).JSON(&personal)
	if personal.ID == "" || personal.Name != "记录.txt" {
		t.Fatal(personal)
	}
	download := func(user string) *testutil.Response { return call(user, "GET", personal.ID, "", nil) }
	if download(f.insider).Want(200).Text() != "sample contents" {
		t.Fatal("missing file bytes")
	}
	_, params, err := mime.ParseMediaType(download(f.insider).Want(200).Header().Get("Content-Disposition"))
	if err != nil || params["filename"] != personal.Name {
		t.Fatalf("download name: %v %v", params, err)
	}
	download(f.outsider).Want(404)
	download(testUserID).Want(404)
	call(f.insider, "PATCH", personal.ID, "", teamfiles.Scope{Kind: teamfiles.Public}).Want(404)
	call(f.insider, "POST", "", "?kind=public", nil).Want(404)
	call(f.insider, "GET", "", "?kind=project&project_id="+uuid.NewString(), nil).Want(404)
	call(f.insider, "PATCH", personal.ID, "", teamfiles.Scope{Kind: teamfiles.Project, ProjectID: f.projectID}).Want(200)
	download(f.outsideAdmin).Want(404)
	addProjectMemberRow(t, f.projectID, f.outsider)
	download(f.outsider).Want(200)
	query := "?kind=project&project_id=" + f.projectID
	var projectList struct {
		Files []teamfiles.File `json:"files"`
		Write bool             `json:"can_write"`
	}
	call(f.outsider, "GET", "", query, nil).Want(200).JSON(&projectList)
	if !projectList.Write || len(projectList.Files) != 1 || projectList.Files[0].CanManage {
		t.Fatal("project uploads must not grant management of a peer's file")
	}
	dbfx.Exec(t, "UPDATE project SET archived_at = now() WHERE id=$1", f.projectID)
	download(f.insider).Want(200)
	call(f.insider, "POST", "", query, nil).Want(404)
	call(f.insider, "DELETE", personal.ID, "", nil).Want(404)
	dbfx.Exec(t, "UPDATE project SET archived_at = NULL WHERE id=$1", f.projectID)
	call(f.outsider, "PATCH", personal.ID, "", teamfiles.Scope{Kind: teamfiles.Personal}).Want(404)
	call(f.outsider, "DELETE", personal.ID, "", nil).Want(404)
	removeProjectMemberRow(t, f.projectID, f.outsider)
	download(testUserID).Want(200)
	dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", f.projectID, f.insider)
	download(f.insider).Want(404)
	call(f.insider, "DELETE", personal.ID, "", nil).Want(404)
	call(testUserID, "PATCH", personal.ID, "", teamfiles.Scope{Kind: teamfiles.Public}).Want(200)
	if err := testHandler.TeamFiles.Close(); err != nil {
		t.Fatal(err)
	}
	if err := testHandler.OpenTeamFiles(dir); err != nil {
		t.Fatal(err)
	}
	download(f.outsider).Want(200)
	var list struct {
		Files []teamfiles.File `json:"files"`
		Write bool             `json:"can_write"`
	}
	call(f.outsider, "GET", "", "?kind=public", nil).Want(200).JSON(&list)
	if list.Write || len(list.Files) != 1 || list.Files[0].ID != personal.ID {
		t.Fatal(list)
	}
	call(f.outsider, "DELETE", personal.ID, "", nil).Want(404)
	other := dbfx.Workspace(t, "other", "team-files-"+uuid.NewString()[:8])
	dbfx.Member(t, other, f.outsider, "admin")
	r := withURLParam(newRequestAs(f.outsider, "GET", base, nil), "fileId", personal.ID)
	r.Header.Set("X-Workspace-ID", other)
	testutil.Call(t, testHandler.TeamFileRequest, r).Want(404)
	r.Header.Set("X-Workspace-ID", testWorkspaceID)
	pat := middleware.WithPersonalAccessToken(r.Context(), middleware.PATAuth{UserID: f.outsider})
	testutil.Call(t, testHandler.TeamFileRequest, r.WithContext(pat)).Want(403)
	guest, _ := createEphemeralMember(t, testWorkspaceID, "files-guest", "guest")
	download(guest).Want(403)
	r.Header.Set("X-Actor-Source", "task_token")
	testutil.Call(t, testHandler.TeamFileRequest, r).Want(403)
	call(testUserID, "DELETE", personal.ID, "", nil).Want(204)
	download(testUserID).Want(404)
}
