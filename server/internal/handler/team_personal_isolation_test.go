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
	"github.com/multica-ai/multica/server/internal/testutil"
)

// Exercise the HTTP grant, native chat task, signed assignment and real
// restricted child together. No native daemon receives a resource token.
func TestTeamPersonalIsolatedRead(t *testing.T) {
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
		proc, err := teamexec.NewSyntheticRun(exe, access, teamexec.Selection{FileID: file.ID})
		if err != nil {
			return err
		}
		return proc.Run(t.Context())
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
