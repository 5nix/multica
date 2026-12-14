package main

import (
	"bytes"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/featureflag"
)

func TestTeamFilesProjectMembershipRoundTrip(t *testing.T) {
	fx := testutil.New(testPool, testWorkspaceID, testUserID)
	fx.WorkspaceID = fx.Workspace(t, "Shared files", "files-"+uuid.NewString())
	fx.Member(t, fx.WorkspaceID, testUserID, "owner")
	member := func(name string) (string, string) {
		t.Helper()
		email := uuid.NewString() + "@example.test"
		id := fx.User(t, name, email)
		fx.Member(t, fx.WorkspaceID, id, "member")
		token, err := generateTestJWT(id, email, name)
		if err != nil {
			t.Fatal(err)
		}
		return id, token
	}
	aliceID, alice := member("Alice")
	bobID, bob := member("Bob")
	projectID := fx.Project(t, "Shared files", testutil.Cols{"visibility": projectaccess.VisibilityPrivate})
	fx.InsertNoID(t, "project_member", testutil.Cols{"workspace_id": fx.WorkspaceID, "project_id": projectID, "user_id": testUserID}, "project_id = $1", projectID)

	t.Setenv("S3_BUCKET", "")
	t.Setenv("LOCAL_UPLOAD_BASE_URL", "")
	t.Setenv("LOCAL_UPLOAD_DIR", t.TempDir())
	flags := featureflag.NewStaticProvider()
	flags.Set(featureflags.TeamFiles, featureflag.Rule{Default: true})
	router, h := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{FeatureFlags: featureflag.NewService(flags)})
	if err := h.OpenTeamFiles(filepath.Join(t.TempDir(), "files")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.TeamFiles.Close() })

	send := func(token string, req *http.Request) *testutil.Response {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Workspace-ID", fx.WorkspaceID)
		return testutil.Call(t, router.ServeHTTP, req)
	}
	call := func(token, method, path string, body any) *testutil.Response {
		return send(token, testutil.JSONRequest(method, path, body))
	}
	const files = "/api/team/v1/files"
	const personal = files + "?kind=personal"
	const public = files + "?kind=public"
	project := files + "?kind=project&project_id=" + projectID
	members := "/api/projects/" + projectID + "/members"
	upload := func(token, path, data string) *testutil.Response {
		t.Helper()
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		part, err := w.CreateFormFile("file", "notes.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(part, data); err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", path, &buf)
		req.Header.Set("Content-Type", w.FormDataContentType())
		return send(token, req)
	}
	read := func(token, path, want string) {
		t.Helper()
		if got := call(token, "GET", path, nil).Want(200).Text(); got != want {
			t.Fatalf("download %s = %q, want %q", path, got, want)
		}
	}
	checkList := func(token, path string, write bool, want map[string]bool) {
		t.Helper()
		var list struct {
			Files []teamfiles.File `json:"files"`
			Write bool             `json:"can_write"`
		}
		call(token, "GET", path, nil).Want(200).JSON(&list)
		got := make(map[string]bool, len(list.Files))
		for _, file := range list.Files {
			got[file.ID] = file.CanManage
		}
		if list.Write != write || len(list.Files) != len(want) || !maps.Equal(got, want) {
			t.Fatalf("%s: got %+v, want write=%t and files=%v", path, list, write, want)
		}
	}

	mine := teamfiles.Scope{Kind: teamfiles.Personal}
	shared := teamfiles.Scope{Kind: teamfiles.Project, ProjectID: projectID}
	published := teamfiles.Scope{Kind: teamfiles.Public}
	call(testToken, "POST", members, map[string][]string{"user_ids": {aliceID, bobID}}).Want(200)
	var private, draft, peer teamfiles.File
	upload(alice, personal, "private").Want(201).JSON(&private)
	upload(alice, project, "draft").Want(201).JSON(&draft)
	upload(bob, project, "peer").Want(201).JSON(&peer)
	privatePath, draftPath, peerPath := files+"/"+private.ID, files+"/"+draft.ID, files+"/"+peer.ID
	checkList(alice, project, true, map[string]bool{draft.ID: true, peer.ID: false})
	read(bob, draftPath, "draft")
	read(alice, peerPath, "peer")
	for _, other := range []string{bob, testToken} {
		checkList(other, personal, true, nil)
		call(other, "GET", privatePath, nil).Want(404)
		call(other, "PATCH", privatePath, shared).Want(404)
		call(other, "DELETE", privatePath, nil).Want(404)
	}
	call(alice, "PATCH", peerPath, mine).Want(404)
	call(alice, "DELETE", peerPath, nil).Want(404)

	call(testToken, "DELETE", members+"/"+aliceID, nil).Want(204)
	call(alice, "GET", project, nil).Want(404)
	upload(alice, project, "blocked").Want(404)
	call(alice, "PATCH", privatePath, shared).Want(404)
	for _, path := range []string{draftPath, peerPath} {
		call(alice, "GET", path, nil).Want(404)
		call(alice, "PATCH", path, mine).Want(404)
		call(alice, "DELETE", path, nil).Want(404)
	}
	read(alice, privatePath, "private")
	read(bob, draftPath, "draft")
	call(testToken, "PATCH", draftPath, published).Want(200)
	checkList(alice, public, false, map[string]bool{draft.ID: false})
	read(alice, draftPath, "draft")
	upload(alice, public, "blocked").Want(404)
	call(alice, "PATCH", draftPath, mine).Want(404)
	call(alice, "DELETE", draftPath, nil).Want(404)
	call(testToken, "PATCH", draftPath, shared).Want(200)
	call(alice, "GET", draftPath, nil).Want(404)

	call(testToken, "POST", members, map[string][]string{"user_ids": {aliceID}}).Want(200)
	checkList(alice, project, true, map[string]bool{draft.ID: false, peer.ID: false})
	read(alice, peerPath, "peer")
	call(alice, "PATCH", draftPath, mine).Want(404)
	call(alice, "DELETE", draftPath, nil).Want(404)
	read(alice, draftPath, "draft")
	var fresh teamfiles.File
	upload(alice, project, "fresh").Want(201).JSON(&fresh)
	read(bob, files+"/"+fresh.ID, "fresh")
	call(alice, "DELETE", files+"/"+fresh.ID, nil).Want(204)
	call(bob, "GET", files+"/"+fresh.ID, nil).Want(404)

	call(alice, "PATCH", privatePath, shared).Want(200)
	read(bob, privatePath, "private")
	call(alice, "PATCH", privatePath, mine).Want(200)
	call(bob, "GET", privatePath, nil).Want(404)
	read(alice, privatePath, "private")
	call(alice, "DELETE", privatePath, nil).Want(204)
	call(alice, "GET", privatePath, nil).Want(404)
}
