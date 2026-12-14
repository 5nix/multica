//go:build darwin || linux

package handler

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/teamexec"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func isolatedReadWorker(t *testing.T) string {
	t.Helper()
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if runtime.GOOS == "linux" {
		for _, tool := range []string{"/usr/bin/bwrap", "/usr/bin/prlimit"} {
			if _, err := os.Stat(tool); errors.Is(err, fs.ErrNotExist) {
				t.Skip("isolation helpers unavailable")
			}
		}
	}
	exe := filepath.Join(t.TempDir(), "isolated-worker")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-race=false", "-o", exe, "../teamexec/testdata/isolated-worker")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture worker: %v: %s", err, out)
	}
	return exe
}

// Exercise the HTTP grant, native chat task, signed assignment and real
// restricted child together. No native daemon receives a resource token.
func TestTeamPersonalIsolatedRead(t *testing.T) {
	exe := isolatedReadWorker(t)
	f := newPersonalFixture(t)
	ctx := context.WithValue(t.Context(), teamFileUserKey{}, testUserID)
	h := testHandler
	file, err := h.TeamFiles.Upload(ctx, testWorkspaceID, teamfiles.Scope{Kind: teamfiles.Personal}, "sample.txt", []byte("private fixture data"))
	if err != nil {
		t.Fatal(err)
	}
	access, err := h.OpenPersonalRun(ctx, f.claim, f.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer access.Close()
	set := func(selected bool) {
		t.Helper()
		path := "/api/team/v1/files/" + file.ID + "/tasks"
		get := withURLParam(newRequest(http.MethodGet, path, nil), "fileId", file.ID)
		addFileTaskSession(t, get, testUserID)
		var resp struct{ Tasks []fileTaskOption }
		testutil.Call(t, h.TeamFileTasks, get).Want(200).JSON(&resp)
		if len(resp.Tasks) != 1 || resp.Tasks[0].ID != f.claim.Task || resp.Tasks[0].Selected == selected {
			t.Fatal("wrong task grant")
		}
		put := withURLParam(newRequest(http.MethodPut, path+"/"+f.claim.Task, map[string]any{"expected_user_id": testUserID, "selected": selected, "version": resp.Tasks[0].Version}), "fileId", file.ID)
		addFileTaskSession(t, put, testUserID)
		chi.RouteContext(put.Context()).URLParams.Add("taskId", f.claim.Task)
		testutil.Call(t, h.TeamFileTasks, put).Want(204)
	}
	read := func() error {
		return access.WithResources(ctx, func(child context.Context, resources PersonalResources) error {
			proc, err := teamexec.NewSyntheticRun(exe, resources, teamexec.Selection{FileID: file.ID})
			if err != nil {
				return err
			}
			return proc.Run(child)
		})
	}
	set(true)
	if err := read(); err != nil {
		t.Fatalf("isolated read: %v", err)
	}
	set(false)
	if err := read(); err == nil {
		t.Fatal("worker read a withdrawn resource")
	}
}

func TestTeamTemplateIsolatedRepositoryAndFile(t *testing.T) {
	exe := isolatedReadWorker(t)
	f := personalChatFixture(t, true)
	h := testHandler
	user := uuidToString(f.chat.member.UserID)
	ctx := context.WithValue(t.Context(), teamFileUserKey{}, user)
	p := &personalRepoRemote{repoSettingsProvider: &repoSettingsProvider{t: t, status: 200}}
	principal := teamrepos.Principal{Scope: teamrepos.Scope{Workspace: testWorkspaceID, Source: teamrepos.Personal, AccountID: 11, InstallationID: 1}, User: user}
	catalog, err := teamrepos.NewGitHubCatalog([]teamrepos.GitHubRegistration{{Principal: principal, Account: "sample", AppID: 7}}, p, p)
	if err != nil {
		t.Fatal(err)
	}
	old := h.TeamRepos
	if err = h.OpenTeamRepoCatalog(catalog, filepath.Join(t.TempDir(), "policies")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.TeamRepos.Close(); h.TeamRepos = old })
	file, err := h.TeamFiles.Upload(ctx, testWorkspaceID, teamfiles.Scope{Kind: teamfiles.Personal}, "input.txt", []byte("private fixture data"))
	if err != nil {
		t.Fatal(err)
	}
	run, err := h.OpenReviewedPersonalRun(ctx, f.claim, f.permit(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	testutil.Call(t, h.TeamRepoRequest, teamRepoRequestAs(t, user, "1", "", map[string]any{"version": 0, "change": "select", "ids": []int{101}})).Want(204)
	choose := func(repo, selected bool) {
		t.Helper()
		call := func(body any) *testutil.Response {
			t.Helper()
			req := teamRepoRequestAs(t, user, "1", "?repository_id=101", body)
			handler := h.TeamRepoTasks
			if !repo {
				req = withURLParam(req, "fileId", file.ID)
				handler = h.TeamFileTasks
			}
			chi.RouteContext(req.Context()).URLParams.Add("taskId", f.claim.Task)
			return testutil.Call(t, handler, req)
		}
		var resp struct{ Tasks []fileTaskOption }
		call(nil).Want(200).JSON(&resp)
		if len(resp.Tasks) != 1 || resp.Tasks[0].Selected == selected {
			t.Fatal("unexpected selection state")
		}
		call(map[string]any{"expected_user_id": user, "version": resp.Tasks[0].Version, "selected": selected}).Want(204)
	}
	choose(false, true)
	choose(true, true)
	inputs := teamexec.Selection{FileID: file.ID, Repository: &teamexec.RepositoryFile{Installation: 1, Repository: 101, Commit: personalCommit, Path: "sample"}}
	read := func() error {
		return run.WithResources(ctx, func(child context.Context, resources PersonalResources) error {
			r, e := teamexec.NewSyntheticRun(exe, resources, inputs)
			if e != nil {
				return e
			}
			return r.Run(child)
		})
	}
	if err = read(); err != nil {
		t.Fatal(err)
	}
	p.onBlob = func() {
		p.onBlob = nil
		choose(false, false)
		choose(false, true)
	}
	if read() == nil {
		t.Fatal("accepted a receipt spanning different user grants")
	}
	if p.onBlob != nil {
		t.Fatal("did not reach the concurrent withdrawal")
	}
	// The interrupted remote read lost its proof, so it needs fresh consent.
	choose(true, true)
	if err = read(); err != nil {
		t.Fatal(err)
	}

	run.Close()
	for _, change := range []string{"unchanged", "withdraw and restore", "provider unavailable"} {
		t.Run(change, func(t *testing.T) {
			finished := false
			err := h.ControlPersonalRun(ctx, f.claim, 1, f.prove, func(_ context.Context, s *PersonalSession) error {
				choose(true, true)
				if err := s.WithResources(func(c context.Context, a PersonalResources) error {
					b, err := a.ReadRepositoryFile(c, 1, 101, personalCommit, "sample")
					if err != nil || string(b) != "hello\n" {
						t.Fatalf("repository read failed: %v", err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				switch change {
				case "withdraw and restore":
					choose(true, false)
					choose(true, true)
				case "provider unavailable":
					p.status = 503
				}
				finished = true
				return nil
			})
			p.status = 200
			if !finished || (err == nil) != (change == "unchanged") {
				t.Fatalf("unexpected repository completion: %v", err)
			}
		})
	}
}
