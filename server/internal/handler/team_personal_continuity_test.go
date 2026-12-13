package handler

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamPersonalContinuityInterrupted(t *testing.T) {
	guest := func(t *testing.T, x *personalFixture) {
		m := x.chat.member
		defer dbfx.Exec(t, "UPDATE member SET role=$2 WHERE id=$1", m.ID, m.Role)
		dbfx.Exec(t, "UPDATE member SET role='guest' WHERE id=$1", m.ID)
	}
	for _, tc := range []struct {
		name      string
		shared    bool
		interrupt func(*testing.T, *personalFixture)
	}{
		{"archived chat", false, func(t *testing.T, x *personalFixture) {
			dbfx.Exec(t, "UPDATE chat_session SET status='archived' WHERE id=$1", x.chat.session)
			dbfx.Exec(t, "UPDATE chat_session SET status='active' WHERE id=$1", x.chat.session)
		}},
		{"owner becomes guest", false, guest},
		{"runtime offline", false, func(t *testing.T, x *personalFixture) {
			dbfx.Exec(t, "UPDATE agent_runtime SET status='offline' WHERE id=$1", x.claim.Runtime)
			dbfx.Exec(t, "UPDATE agent_runtime SET status='online' WHERE id=$1", x.claim.Runtime)
		}},
		{"template caller becomes guest", true, guest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := personalChatFixture(t, tc.shared)
			ctx := t.Context()
			var run *PersonalRun
			var err error
			if tc.shared {
				run, err = testHandler.OpenReviewedPersonalRun(ctx, x.claim, x.permit(), 1)
			} else {
				run, err = testHandler.OpenPersonalRun(ctx, x.claim, x.permit())
			}
			if err != nil {
				t.Fatal(err)
			}
			defer run.Close()
			entered := false
			err = run.WithResources(ctx, func(context.Context, PersonalResources) error {
				entered = true
				tc.interrupt(t, x)
				return nil
			})
			if !entered || !errors.Is(err, teamfiles.ErrDenied) {
				t.Fatalf("interrupted reader entered=%v, result=%v", entered, err)
			}
			if tc.shared {
				review := templateAPI(t, x.chat, testUserID, nil, http.StatusOK)
				if !review.Approved || review.Version != 1 {
					t.Fatal("caller role change also retired the template review")
				}
			}
			if !errors.Is(run.CheckAccess(ctx), teamfiles.ErrDenied) || run.Renew(x.permit()) == nil {
				t.Fatal("restored authority revived the interrupted run")
			}
		})
	}
}

func TestTeamPersonalContinuityUnrelatedChanges(t *testing.T) {
	x := personalChatFixture(t, true)
	_, other := createEphemeralMember(t, testWorkspaceID, "unrelated", "member")
	ctx := t.Context()
	run, err := testHandler.OpenReviewedPersonalRun(ctx, x.claim, x.permit(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	err = run.WithResources(ctx, func(context.Context, PersonalResources) error {
		dbfx.Exec(t, "UPDATE member SET role='guest' WHERE id=$1", other)
		dbfx.Exec(t, "UPDATE agent_runtime SET status='online', last_seen_at=last_seen_at+interval '1 second' WHERE id=$1", x.claim.Runtime)
		dbfx.Exec(t, "UPDATE agent SET name='Renamed', runtime_id=runtime_id WHERE id=$1", x.chat.agent)
		dbfx.Exec(t, "UPDATE chat_session SET title='Renamed chat' WHERE id=$1", x.chat.session)
		return nil
	})
	if err != nil {
		t.Fatal("unrelated changes interrupted the reader", err)
	}
	if err := run.Renew(x.permit()); err != nil {
		t.Fatal(err)
	}
}

func TestTeamPersonalContinuityProjectFile(t *testing.T) {
	for _, visibility := range []string{"private", "workspace", "deleted"} {
		t.Run(visibility, func(t *testing.T) {
			x := newPersonalFixture(t)
			ctx := context.WithValue(t.Context(), teamFileUserKey{}, testUserID)
			initial := visibility
			if initial == "deleted" {
				initial = "workspace"
			}
			project := dbfx.Project(t, "Selected input", testutil.Cols{"visibility": initial})
			if visibility == "private" {
				addProjectMemberRow(t, project, testUserID)
			}
			h := testHandler
			file, err := h.TeamFiles.Upload(ctx, testWorkspaceID, teamfiles.Scope{Kind: teamfiles.Project, ProjectID: project}, "input.txt", []byte("project input"))
			if err != nil {
				t.Fatal(err)
			}
			run, err := h.OpenPersonalRun(ctx, x.claim, x.permit())
			if err != nil {
				t.Fatal(err)
			}
			defer run.Close()
			path := "/api/team/v1/files/" + file.ID + "/tasks"
			get := withURLParam(newRequest(http.MethodGet, path, nil), "fileId", file.ID)
			addFileTaskSession(t, get, testUserID)
			var resp struct{ Tasks []fileTaskOption }
			testutil.Call(t, h.TeamFileTasks, get).Want(200).JSON(&resp)
			if len(resp.Tasks) != 1 || resp.Tasks[0].ID != x.claim.Task || resp.Tasks[0].Selected {
				t.Fatal("expected the current task without a selection")
			}
			put := withURLParam(newRequest(http.MethodPut, path+"/"+x.claim.Task, map[string]any{
				"expected_user_id": testUserID, "selected": true, "version": resp.Tasks[0].Version,
			}), "fileId", file.ID)
			addFileTaskSession(t, put, testUserID)
			chi.RouteContext(put.Context()).URLParams.Add("taskId", x.claim.Task)
			testutil.Call(t, h.TeamFileTasks, put).Want(204)

			interrupted := false
			err = run.WithResources(ctx, func(child context.Context, resources PersonalResources) error {
				if data, err := resources.ReadFile(child, file.ID); err != nil || string(data) != "project input" {
					t.Fatalf("initial project read failed: %v", err)
				}
				if visibility == "deleted" {
					if err := h.TeamFiles.Delete(ctx, testWorkspaceID, file.ID); err != nil {
						t.Fatal(err)
					}
				} else if visibility == "private" {
					removeProjectMemberRow(t, project, testUserID)
					addProjectMemberRow(t, project, testUserID)
				} else {
					dbfx.Exec(t, "UPDATE project SET visibility='private' WHERE id=$1", project)
					dbfx.Exec(t, "UPDATE project SET visibility='workspace' WHERE id=$1", project)
				}
				interrupted = true
				return nil
			})
			if !interrupted {
				t.Fatalf("reader denied before the project access change: %v", err)
			}
			if _, err := h.TeamFiles.Revision(ctx, testWorkspaceID, file.ID); err != nil && visibility != "deleted" {
				t.Fatal("project access was not restored", err)
			}
			if !errors.Is(err, teamfiles.ErrDenied) {
				t.Errorf("reader completed across a project access gap: %v", err)
			}
			if data, err := run.ReadFile(ctx, file.ID); !errors.Is(err, teamfiles.ErrDenied) || len(data) != 0 {
				t.Fatalf("old selection returned %d bytes after project access resumed: %v", len(data), err)
			}
		})
	}
}

// A first grant has no watch row for an in-flight revocation to delete.
// Complete both sides of that interleaving before making any resource read.
func TestTeamPersonalContinuityConcurrentFirstGrant(t *testing.T) {
	x := newPersonalFixture(t)
	ctx := context.WithValue(t.Context(), teamFileUserKey{}, testUserID)
	project := dbfx.Project(t, "Concurrent selection", testutil.Cols{"visibility": "private"})
	addProjectMemberRow(t, project, testUserID)
	h := testHandler
	file, err := h.TeamFiles.Upload(ctx, testWorkspaceID, teamfiles.Scope{Kind: teamfiles.Project, ProjectID: project}, "input.txt", []byte("first grant"))
	if err != nil {
		t.Fatal(err)
	}
	run, err := h.OpenPersonalRun(ctx, x.claim, x.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	path := "/api/team/v1/files/" + file.ID + "/tasks"
	selectFile := func() int {
		get := withURLParam(newRequest(http.MethodGet, path, nil), "fileId", file.ID)
		addFileTaskSession(t, get, testUserID)
		var resp struct{ Tasks []fileTaskOption }
		testutil.Call(t, h.TeamFileTasks, get).Want(200).JSON(&resp)
		if len(resp.Tasks) != 1 || resp.Tasks[0].ID != x.claim.Task || resp.Tasks[0].Selected {
			t.Fatal("expected one unselected task")
		}
		put := withURLParam(newRequest(http.MethodPut, path+"/"+x.claim.Task, map[string]any{
			"expected_user_id": testUserID, "selected": true, "version": resp.Tasks[0].Version,
		}), "fileId", file.ID)
		addFileTaskSession(t, put, testUserID)
		chi.RouteContext(put.Context()).URLParams.Add("taskId", x.claim.Task)
		bounded, cancel := context.WithTimeout(put.Context(), 3*time.Second)
		defer cancel()
		reply := testutil.Call(t, h.TeamFileTasks, put.WithContext(bounded))
		if bounded.Err() != nil {
			t.Fatal("selection waited on revocation")
		}
		return reply.Code
	}
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if tag, err := tx.Exec(ctx, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, testUserID); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("remove project member: %v, %v", tag, err)
	}
	status := selectFile()
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	addProjectMemberRow(t, project, testUserID)
	if data, err := run.ReadFile(ctx, file.ID); !errors.Is(err, teamfiles.ErrDenied) || len(data) != 0 {
		t.Fatalf("concurrent selection returned HTTP %d and restored %d bytes after readmission: %v", status, len(data), err)
	}
	if status != http.StatusNotFound {
		t.Fatalf("expected denial during membership removal, got HTTP %d", status)
	}
	if status := selectFile(); status != http.StatusNoContent {
		t.Fatalf("fresh selection returned HTTP %d", status)
	}
	if data, err := run.ReadFile(ctx, file.ID); err != nil || string(data) != "first grant" {
		t.Fatalf("fresh consent failed: %v", err)
	}
}
