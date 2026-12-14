package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func addSecondProjectRepo(t *testing.T, project, url, ref string) {
	t.Helper()
	req := newRequest(http.MethodPost, "/api/projects/"+project+"/resources", map[string]any{
		"resource_type": "github_repo", "resource_ref": map[string]string{"url": url, "ref": ref},
	})
	testutil.Call(t, testHandler.CreateProjectResource, withURLParam(req, "id", project)).Want(http.StatusCreated)
}

const secondProjectURL = "https://github.com/example/reference"

func TestTeamProjectMultiGrant(t *testing.T) {
	for _, when := range []string{"two repositories", "same directory", "old worker"} {
		t.Run(when, func(t *testing.T) {
			f, project, base, _, _ := newProjectWork(t)
			url := secondProjectURL
			if when == "same directory" {
				url = "https://github.com/another/Shared-Board.git"
			}
			addSecondProjectRepo(t, project, url, base)
			var got *AgentTaskResponse
			if when == "old worker" {
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+f.primary.RuntimeID+"/tasks/claim", nil)
				req.Header.Set("X-Client-Capabilities", "project-handoff-v2,task-scoped-repos-v1,project-branch-v1,project-create-v1,project-sparse-v1")
				var out struct {
					Task *AgentTaskResponse `json:"task"`
				}
				testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(req, "runtimeId", f.primary.RuntimeID)).Want(http.StatusOK).JSON(&out)
				got = out.Task
			} else {
				got = claimProjectWork(t, f.primary.RuntimeID, true)
			}
			if got == nil || len(got.Repos) != 2 || len(got.ProjectResources) != 2 {
				t.Fatal("missing project repositories")
			}
			if when == "two repositories" {
				if !got.ExecutionReleaseSupported || !got.ProjectHandoff.Valid() {
					t.Fatal("no handoff for two distinct project repositories")
				}
			} else if got.ExecutionReleaseSupported || got.ProjectHandoff != nil {
				t.Fatal("expected ordinary checkout only")
			}
		})
	}
}

func TestTeamProjectMultiRetry(t *testing.T) {
	for _, when := range []string{"resource replaced before failure", "resource removed before claim", "ref changed before start", "legacy successor", "membership renewed before failure", "membership renewed before claim", "membership renewed before start", "membership renewed after start", "membership retained", "upgrade required"} {
		t.Run(when, func(t *testing.T) {
			f, project, base, _, _ := newProjectWork(t)
			addSecondProjectRepo(t, project, secondProjectURL, base)
			if strings.HasPrefix(when, "membership ") {
				dbfx.Exec(t, "UPDATE project SET visibility='private' WHERE id=$1", project)
				addProjectMemberRow(t, project, testUserID)
			}
			renew := func() {
				t.Helper()
				dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, testUserID)
				addProjectMemberRow(t, project, testUserID)
			}
			first := claimProjectWork(t, f.primary.RuntimeID, true)
			if first == nil || !first.ProjectHandoff.Valid() || len(first.ProjectHandoff.Checkout.Repositories) != 2 {
				t.Fatal("missing complete grant")
			}
			report := startTraeDisconnect(t, *first, testUserID)
			h := first.ProjectHandoff
			for _, repo := range h.Checkout.Repositories {
				h.Files = append(h.Files, protocol.ProjectEdit{ResourceID: repo.ResourceID, Path: "draft.md", Created: true, Content: []byte("draft for " + repo.ResourceID)})
			}
			report.ExecutionRelease.ProjectHandoff = h
			report.ExecutionRelease.ProjectEditDigest = h.Digest()
			if when == "resource replaced before failure" {
				dbfx.Exec(t, "UPDATE project_resource SET id=gen_random_uuid() WHERE project_id=$1 AND resource_ref->>'url'=$2", project, secondProjectURL)
			}
			if when == "membership renewed before failure" {
				renew()
			}
			fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+first.ID+"/fail", report)
			testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", first.ID)).Want(http.StatusOK)
			if when == "resource replaced before failure" || when == "membership renewed before failure" {
				if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", first.ID) != 0 {
					t.Fatal("obsolete project grant allowed retry")
				}
				return
			}
			var child string
			dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1", first.ID).Scan(&child)
			dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", child)
			if when == "membership renewed before claim" {
				renew()
			} else if when == "resource removed before claim" {
				dbfx.Exec(t, "DELETE FROM project_resource WHERE project_id=$1 AND resource_ref->>'url'=$2", project, secondProjectURL)
			}
			if when == "membership renewed before claim" || when == "resource removed before claim" {
				if claimProjectWork(t, f.primary.RuntimeID, true) != nil || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", child) != 0 {
					t.Fatal("partial project delivered")
				}
				return
			}
			row := f.primary
			if when == "legacy successor" || when == "upgrade required" {
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+row.RuntimeID+"/tasks/claim", nil)
				req.Header.Set("X-Client-Capabilities", "project-handoff-v2,task-scoped-repos-v1,project-branch-v1,project-create-v1,project-sparse-v1")
				var out struct {
					Task *AgentTaskResponse `json:"task"`
				}
				testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(req, "runtimeId", row.RuntimeID)).Want(http.StatusOK).JSON(&out)
				if out.Task != nil || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", child) != 0 {
					t.Fatal("old worker received multiple repositories")
				}
				row = f.backup
			}
			if when == "upgrade required" {
				readFallbackTrace(t, traceRequest(child), http.StatusOK, "waiting_for_upgrade")
				assertWaitNotices(t, child, testUserID, 0)
				for range 2 {
					if old := claimProjectWork(t, row.RuntimeID, false); old != nil {
						t.Fatal("incompatible worker received pending work")
					}
					if dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", child) != 0 {
						t.Fatal("incompatible worker received a token")
					}
					trace := readFallbackTrace(t, traceRequest(child), http.StatusOK, "draft.md", "project_handoff", secondProjectURL)
					if len(trace) != 2 || trace[0].Status != "queued" || trace[0].Waiting || !trace[0].WaitingForUpgrade || trace[0].Selection == nil || trace[1].WaitingForUpgrade {
						t.Errorf("missing upgrade information for the selected row: %+v", trace)
					}
				}
				assertWaitNotices(t, child, testUserID, 1)
			}
			next := claimProjectWork(t, row.RuntimeID, true)
			if next == nil || next.ID != child || next.ProjectHandoff == nil || len(next.ProjectHandoff.Files) > 0 || next.ProjectHandoffDigest != h.Digest() {
				t.Fatal("lost or disclosed work before start")
			}
			if when == "upgrade required" {
				readFallbackTrace(t, traceRequest(child), http.StatusOK, "waiting_for_upgrade")
				assertWaitNotices(t, child, testUserID, 1)
			}
			start := func(multi bool, want int) {
				caps := []string{"project-handoff-v2"}
				if multi {
					caps = append(caps, "project-multi-v1")
				}
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+child+"/start", map[string]any{"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "capabilities": caps})
				res := testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", child)).Want(want)
				if want == http.StatusOK {
					var ack AgentTaskResponse
					res.JSON(&ack)
					if ack.ProjectHandoff.Digest() != h.Digest() {
						t.Fatal("incomplete multi-repository start")
					}
				}
			}
			start(false, http.StatusConflict)
			if when == "membership renewed before start" {
				renew()
				start(true, http.StatusConflict)
				return
			}
			if when == "ref changed before start" {
				dbfx.Exec(t, "UPDATE project_resource SET resource_ref=jsonb_set(resource_ref,'{ref}',to_jsonb('main'::text)) WHERE project_id=$1 AND resource_ref->>'url'=$2", project, secondProjectURL)
				start(true, http.StatusConflict)
				return
			}
			start(true, http.StatusOK)
			if when == "membership renewed after start" {
				renew()
				start(true, http.StatusConflict)
				return
			}
			start(true, http.StatusOK)
		})
	}
}
