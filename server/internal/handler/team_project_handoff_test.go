package handler

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func claimProjectWork(t *testing.T, runtime string, supported bool) *AgentTaskResponse {
	t.Helper()
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtime+"/tasks/claim", nil)
	if supported {
		req.Header.Set("X-Client-Capabilities", "project-handoff-v2,task-scoped-repos-v1,project-branch-v1,project-create-v1,project-sparse-v1,project-multi-v1,project-directories-v1,project-chat-v1,project-autopilot-v1,project-plan-v1")
	}
	var out struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(req, "runtimeId", runtime)).Want(http.StatusOK).JSON(&out)
	return out.Task
}

func newProjectWork(t *testing.T) (nativeFallbackFixture, string, string, string, string) {
	t.Helper()
	f := newNativeFallback(t, true)
	f.useTrae(t, &f.primary)
	f.recoverPrimary(t)
	project := dbfx.Project(t, "Project work")
	base, bare := linkBoardOrigin(t, project)
	issue := createIssueForTest(t, map[string]any{"title": "Continue work.txt", "status": "todo", "project_id": project, "assignee_type": "agent", "assignee_id": f.agent})
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
	dbfx.Cleanup(t, "DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent)
	return f, project, base, issue.ID, bare
}

func TestTeamProjectHandoff(t *testing.T) {
	f, project, base, issueID, _ := newProjectWork(t)
	var previous string
	for attempt := 0; attempt <= 3; attempt++ {
		row := f.primary
		if attempt == 3 {
			row = f.backup
		}
		got := claimProjectWork(t, row.RuntimeID, true)
		if got == nil || got.ProjectID != project || len(got.Repos) != 1 || got.Repos[0].Ref != base || !got.ProjectHandoff.Valid() ||
			got.IssueID != issueID || got.PriorSessionID != "" || got.PriorWorkDir != "" || got.AuthToken == "" || got.RuntimeID != row.RuntimeID {
			t.Fatalf("attempt %d did not receive authorized project work", attempt)
		}
		if len(got.ProjectHandoff.Files) != 0 {
			t.Fatal("claim leaked project files before start")
		}
		if attempt > 0 {
			old := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+got.ID+"/start", map[string]string{"runtime_id": got.RuntimeID, "dispatched_at": *got.DispatchedAt})
			testutil.Call(t, testHandler.StartTask, withURLParam(old, "taskId", got.ID)).Want(http.StatusConflict)
		}
		start := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+got.ID+"/start", map[string]any{"runtime_id": got.RuntimeID, "dispatched_at": *got.DispatchedAt, "capabilities": []string{"project-handoff-v2"}})
		var ack AgentTaskResponse
		testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", got.ID)).Want(http.StatusOK).JSON(&ack)
		if attempt > 0 {
			if !ack.ProjectHandoff.Valid() || len(ack.ProjectHandoff.Files) != 1 || ack.ProjectHandoff.Digest() != got.ProjectHandoffDigest {
				t.Fatal("authorized start did not release prior edits")
			}
			got.ProjectHandoff = ack.ProjectHandoff
		}
		cache := repocache.New(t.TempDir(), slog.Default())
		dir := cachedBoardCheckout(t, *got, base, cache)()
		bare := cache.Lookup(got.WorkspaceID, boardRepoURL)
		for range 2 {
			if err := repocache.RestoreProjectWork(t.Context(), bare, dir, got.ProjectHandoff); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(dir, "work.txt")
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "shared base\n"+strings.Repeat("in progress\n", attempt) || dir == previous {
			t.Fatalf("attempt %d lost the file or reused the old root", attempt)
		}
		if _, err := os.Stat(filepath.Join(dir, ".env")); !os.IsNotExist(err) {
			t.Fatal("private file crossed directories")
		}
		editor := repocache.NewProjectEditor(bare, dir, got.ProjectHandoff, got.ProjectCreateSupported)
		if err := editor.Write(t.Context(), path, append(data, "in progress\n"...)); err != nil {
			t.Fatal(err)
		}
		if attempt == 3 {
			// A replay of the same start is allowed only while this exact
			// project resource remains authorized.
			repeat := func(want int) {
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+got.ID+"/start", map[string]any{"runtime_id": got.RuntimeID, "dispatched_at": *got.DispatchedAt, "capabilities": []string{"project-handoff-v2"}})
				res := testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", got.ID)).Want(want)
				if want == http.StatusOK {
					var replay AgentTaskResponse
					res.JSON(&replay)
					if replay.ProjectHandoff.Digest() != got.ProjectHandoffDigest {
						t.Fatal("replayed start changed edits")
					}
				}
			}
			repeat(http.StatusOK)
			dbfx.Exec(t, "UPDATE project_resource SET id=gen_random_uuid() WHERE project_id=$1", project)
			repeat(http.StatusConflict)
			if got.Agent.Model != row.Model || !strings.Contains(boardGit(t, dir, "diff"), strings.Repeat("+in progress\n", 3)+"+in progress") {
				t.Fatal("backup did not continue the primary edits")
			}
			if repocache.RestoreProjectWork(t.Context(), bare, dir, got.ProjectHandoff) == nil {
				t.Fatal("late restore overwrote local edits")
			}
			t.Logf("backup continued three pending edits on %s with an independent cache and root", base)
			return
		}
		if !got.ExecutionReleaseSupported || got.DispatchedAt == nil {
			t.Fatal("missing project release grant")
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(dir), ".env"), []byte("private fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		report := startTraeDisconnect(t, *got, testUserID)
		report.WorkDir = filepath.Dir(dir)
		report.ExecutionRelease.ProjectHandoff, err = editor.Finish(t.Context())
		if err != nil || len(report.ExecutionRelease.ProjectHandoff.Files) != 1 {
			t.Fatalf("unexpected capture: %v", err)
		}
		report.ExecutionRelease.ProjectEditDigest = report.ExecutionRelease.ProjectHandoff.Digest()
		for range 2 {
			fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+got.ID+"/fail", report)
			testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", got.ID)).Want(http.StatusOK)
		}
		if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", got.ID) != 1 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", got.ID) != 0 {
			t.Fatal("old generation was not retired exactly once")
		}
		if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND (project_handoff IS NOT NULL OR release_project IS NOT NULL)", got.ID) != 0 {
			t.Fatal("terminal generation retained project work")
		}
		dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE retry_of_task_id=$1 AND status='deferred'", got.ID)
		previous = dir
	}
}

func TestTeamProjectHandoffRefusal(t *testing.T) {
	for _, scenario := range []string{"old client", "missing evidence", "digest mismatch", "writer active", "tool use", "other resource", "private file", "replaced before failure", "replaced after failure", "legacy successor", "v1 successor", "v2 branch successor", "tracked-only successor", "flat-only successor", "non-sparse successor", "plan-less successor", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			f, project, base, _, _ := newProjectWork(t)
			if scenario == "non-sparse successor" {
				setHandoffDirectory(t, project, "app")
			}
			if scenario == "v2 branch successor" {
				dbfx.Exec(t, "UPDATE project_resource SET resource_ref=jsonb_build_object('url',$2::text,'ref','main') WHERE project_id=$1", project, boardRepoURL)
			}
			got := claimProjectWork(t, f.primary.RuntimeID, scenario != "old client")
			if got == nil {
				t.Fatal("missing initial claim")
			}
			if scenario == "old client" {
				if got.ProjectHandoff != nil || got.ExecutionReleaseSupported {
					t.Fatal("legacy worker received project release grant")
				}
				return
			}
			if got.ProjectHandoff == nil {
				t.Fatal("missing project work")
			}
			report := startTraeDisconnect(t, *got, testUserID)
			report.ExecutionRelease.ProjectHandoff = got.ProjectHandoff
			if scenario == "v2 branch successor" {
				report.ExecutionRelease.ProjectHandoff.Checkout.Commit = base
			}
			if strings.HasSuffix(scenario, "successor") {
				report.ExecutionRelease.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: "work.txt", BaseBlob: strings.Repeat("a", 40), Content: []byte("pending")}}
			}
			if scenario == "tracked-only successor" {
				if !got.ProjectCreateSupported {
					t.Fatal("missing create capability")
				}
				report.ExecutionRelease.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: "draft.txt", Created: true, Content: []byte("new draft")}}
			}
			if scenario == "flat-only successor" {
				if !got.ProjectDirectoriesSupported {
					t.Fatal("missing directory support")
				}
				report.ExecutionRelease.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: "src/review/draft.md", Created: true, CreatedParents: 2, Content: []byte("nested")}}
			}
			if scenario == "plan-less successor" {
				if !got.ProjectPlanSupported {
					t.Fatal("no plan support on the first claim")
				}
				report.ExecutionRelease.ProjectHandoff.Files = nil
				report.ExecutionRelease.ProjectHandoff.Plan = protocol.ProjectPlan{{Content: "Check formatter", Status: "pending", Priority: "medium"}}
			}
			report.ExecutionRelease.ProjectEditDigest = got.ProjectHandoff.Digest()
			replace := func() {
				dbfx.Exec(t, "UPDATE project_resource SET id=gen_random_uuid() WHERE project_id=$1", project)
			}
			switch scenario {
			case "missing evidence":
				report.ExecutionRelease.ProjectHandoff = nil
			case "digest mismatch":
				report.ExecutionRelease.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: "work.txt", BaseBlob: strings.Repeat("0", 40), Content: []byte("unobserved")}}
			case "writer active":
				report.ExecutionRelease.WriterReleased = false
			case "tool use":
				report.NoToolCallsStarted = false
			case "other resource":
				report.ExecutionRelease.ProjectHandoff.Checkout.ResourceID = project
			case "private file":
				report.ExecutionRelease.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: ".env", BaseBlob: strings.Repeat("0", 40), Content: []byte("fixture")}}
			case "replaced before failure":
				replace()
			case "cancelled":
				if _, err := testHandler.TaskService.CancelTask(t.Context(), parseUUID(got.ID)); err != nil {
					t.Fatal(err)
				}
			}
			fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+got.ID+"/fail", report)
			resp := testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", got.ID))
			if scenario != "cancelled" {
				resp.Want(http.StatusOK)
			}
			if scenario == "replaced after failure" || strings.HasSuffix(scenario, "successor") {
				var child string
				dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1", got.ID).Scan(&child)
				if scenario == "replaced after failure" {
					replace()
				}
				dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", child)
				var invalid *AgentTaskResponse
				if scenario == "v1 successor" || scenario == "v2 branch successor" || scenario == "tracked-only successor" || scenario == "flat-only successor" || scenario == "non-sparse successor" || scenario == "plan-less successor" {
					req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+f.primary.RuntimeID+"/tasks/claim", nil)
					caps := "project-handoff-v1,task-scoped-repos-v1"
					if scenario == "v2 branch successor" {
						caps = "project-handoff-v2,task-scoped-repos-v1"
					}
					if scenario == "tracked-only successor" {
						caps = "project-handoff-v2,task-scoped-repos-v1,project-branch-v1"
					}
					if scenario == "flat-only successor" || scenario == "plan-less successor" {
						caps = "project-handoff-v2,task-scoped-repos-v1,project-branch-v1,project-create-v1,project-sparse-v1,project-multi-v1"
					}
					if scenario == "non-sparse successor" {
						caps = "project-handoff-v2,task-scoped-repos-v1,project-branch-v1,project-create-v1"
					}
					req.Header.Set("X-Client-Capabilities", caps)
					var response struct {
						Task *AgentTaskResponse `json:"task"`
					}
					testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(req, "runtimeId", f.primary.RuntimeID)).Want(http.StatusOK).JSON(&response)
					invalid = response.Task
				} else {
					invalid = claimProjectWork(t, f.primary.RuntimeID, scenario == "replaced after failure")
				}
				if invalid != nil || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", child) != 0 {
					t.Fatal("unauthorized successor received project work")
				}
				if strings.HasSuffix(scenario, "successor") {
					if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND project_handoff IS NOT NULL", child) != 1 {
						t.Fatal("old worker discarded project handoff")
					}
					if old := claimProjectWork(t, f.backup.RuntimeID, false); old != nil {
						t.Fatal("last row disclosed files to old worker")
					}
					next := claimProjectWork(t, f.backup.RuntimeID, true)
					if next == nil || next.ID != child || next.ProjectHandoffDigest != report.ExecutionRelease.ProjectEditDigest || len(next.ProjectHandoff.Files) != 0 || len(next.ProjectHandoff.Plan) != 0 {
						t.Fatal("compatible backup could not resume the same queued task")
					}
					if scenario == "flat-only successor" || scenario == "plan-less successor" {
						legacy := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+child+"/start", map[string]any{"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "capabilities": []string{"project-handoff-v2", "project-create-v1"}})
						testutil.Call(t, testHandler.StartTask, withURLParam(legacy, "taskId", child)).Want(http.StatusConflict)
						if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND status='dispatched'", child) != 1 {
							t.Fatal("incompatible start consumed the claim")
						}
					}
					if scenario == "plan-less successor" {
						start := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+child+"/start", map[string]any{"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "capabilities": []string{"project-handoff-v2", "project-plan-v1"}})
						var resumed AgentTaskResponse
						testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", child)).Want(http.StatusOK).JSON(&resumed)
						if !next.ProjectPlanSupported || resumed.ProjectHandoff.Digest() != next.ProjectHandoffDigest || len(resumed.ProjectHandoff.Plan) != 1 {
							t.Fatal("plan was not restored at start")
						}
					}
				}
				return
			}
			if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", got.ID) != 0 {
				t.Fatal("unsafe successor created")
			}
		})
	}
}

func setHandoffDirectory(t *testing.T, project, directory string) {
	t.Helper()
	dbfx.Exec(t, "UPDATE project_resource SET resource_ref=jsonb_set(resource_ref,'{sparse_paths}',jsonb_build_array($2::text)) WHERE project_id=$1", project, directory)
}

func TestTeamProjectSparseHandoff(t *testing.T) {
	for _, when := range []string{"before failure", "before claim", "before start", "old worker"} {
		t.Run(when, func(t *testing.T) {
			f, project, _, _, _ := newProjectWork(t)
			setHandoffDirectory(t, project, "app")
			if when == "old worker" {
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+f.primary.RuntimeID+"/tasks/claim", nil)
				req.Header.Set("X-Client-Capabilities", "project-handoff-v2,task-scoped-repos-v1,project-branch-v1,project-create-v1")
				var out struct {
					Task *AgentTaskResponse `json:"task"`
				}
				testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(req, "runtimeId", f.primary.RuntimeID)).Want(http.StatusOK).JSON(&out)
				if out.Task == nil || out.Task.ProjectHandoff != nil || out.Task.ExecutionReleaseSupported {
					t.Fatal("legacy worker must retain ordinary checkout only")
				}
				return
			}
			got := claimProjectWork(t, f.primary.RuntimeID, true)
			if got == nil || !got.ProjectHandoff.Valid() || !got.ExecutionReleaseSupported {
				t.Fatal("missing sparse checkout grant")
			}
			report := startTraeDisconnect(t, *got, testUserID)
			report.ExecutionRelease.ProjectHandoff = got.ProjectHandoff
			got.ProjectHandoff.Files = []protocol.ProjectEdit{{Path: "app/draft.md", Created: true, Content: []byte("keep work")}}
			report.ExecutionRelease.ProjectEditDigest = got.ProjectHandoff.Digest()
			if when == "before failure" {
				setHandoffDirectory(t, project, "other")
			}
			fail := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+got.ID+"/fail", report)
			testutil.Call(t, testHandler.FailTask, withURLParam(fail, "taskId", got.ID)).Want(http.StatusOK)
			if when == "before failure" {
				if taskCount := dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", got.ID); taskCount != 0 {
					t.Fatal("changed directories allowed a retry")
				}
				return
			}
			var child string
			dbfx.QueryRow(t, "SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1", got.ID).Scan(&child)
			dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", child)
			if when == "before claim" {
				setHandoffDirectory(t, project, "other")
			}
			next := claimProjectWork(t, f.primary.RuntimeID, true)
			if when == "before claim" {
				if next != nil || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", child) != 0 {
					t.Fatal("changed directories allowed delivery")
				}
				return
			}
			if next == nil || next.ID != child || next.ProjectHandoff == nil || len(next.ProjectHandoff.Files) != 0 {
				t.Fatal("expected a pending sparse handoff")
			}
			legacy := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+child+"/start", map[string]any{"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "capabilities": []string{"project-handoff-v2"}})
			testutil.Call(t, testHandler.StartTask, withURLParam(legacy, "taskId", child)).Want(http.StatusConflict)
			if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND status='dispatched'", child) != 1 {
				t.Fatal("legacy start consumed the sparse claim")
			}
			setHandoffDirectory(t, project, "other")
			start := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+child+"/start", map[string]any{"runtime_id": next.RuntimeID, "dispatched_at": *next.DispatchedAt, "capabilities": []string{"project-handoff-v2", "project-sparse-v1"}})
			testutil.Call(t, testHandler.StartTask, withURLParam(start, "taskId", child)).Want(http.StatusConflict)
		})
	}
}
