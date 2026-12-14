package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamProjectAgentAccess(t *testing.T) {
	for _, entry := range []string{"chat", "run_only", "create_issue"} {
		for _, change := range []string{"private", "waiting", "other member", "same member", "before start", "offline before start", "archive and restore"} {
			t.Run(entry+"/"+change, func(t *testing.T) {
				f := newFallbackChat(t, true)
				project := dbfx.Project(t, "Project review")
				dbfx.Insert(t, "project_resource", testutil.Cols{
					"project_id": project, "workspace_id": testWorkspaceID, "position": 0,
					"resource_type": "github_repo", "resource_ref": `{"url":"` + entryProjectRepo + `"}`,
				})
				if change == "waiting" {
					waitBackupOffline(t, f.nativeFallbackFixture)
				}
				if change == "offline before start" {
					f.recoverPrimary(t)
				}
				run := startProjectEntry(t, &f, entry, project, false)
				member := uuidToString(f.member.UserID)
				path := "/api/agents/" + f.agent
				claim := func() *AgentTaskResponse { return claimProjectWork(t, f.backup.RuntimeID, true) }
				var delivered *AgentTaskResponse
				if change == "before start" || change == "offline before start" {
					if change == "offline before start" {
						delivered = claimProjectWork(t, f.primary.RuntimeID, true)
						dbfx.Exec(t, "UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
					} else {
						delivered = claim()
					}
					if delivered == nil || delivered.ID != run.id || delivered.DispatchedAt == nil {
						t.Fatal("missing project delivery")
					}
				}
				if change == "archive and restore" {
					testutil.Call(t, testHandler.ArchiveAgent, withURLParam(newRequest(http.MethodPost, path+"/archive", nil), "id", f.agent)).Want(http.StatusOK)
					if taskStatus(t, run.id) != "cancelled" {
						t.Fatal("archive left an active task")
					}
					testutil.Call(t, testHandler.RestoreAgent, withURLParam(newRequest(http.MethodPost, path+"/restore", nil), "id", f.agent)).Want(http.StatusOK)
					if claim() != nil {
						t.Fatal("restore revived a cancelled assignment")
					}
					fresh := startProjectEntry(t, &f, entry, project, false)
					got := claim()
					if got == nil || got.ID != fresh.id || got.ID == run.id || got.ProjectID != project {
						t.Fatal("new assignment did not use the restored agent")
					}
					return
				}
				body := map[string]any{"permission_mode": "private"}
				if change == "same member" || change == "other member" {
					target := member
					if change == "other member" {
						target, _ = createEphemeralMember(t, testWorkspaceID, "other-project-member", "member")
					}
					body = map[string]any{"permission_mode": "public_to", "invocation_targets": []map[string]string{{"target_type": "member", "target_id": target}}}
				}
				testutil.Call(t, testHandler.UpdateAgent, withURLParam(newRequest(http.MethodPut, path, body), "id", f.agent)).Want(http.StatusOK)
				if delivered != nil {
					req := newOwnerDaemonRequest(http.MethodPost, "/start", map[string]any{"runtime_id": delivered.RuntimeID, "dispatched_at": delivered.DispatchedAt})
					testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", run.id)).Want(http.StatusConflict)
					if status := taskStatus(t, run.id); status != "failed" {
						t.Fatalf("revoked dispatch was left %s", status)
					}
					if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", run.id) != 0 {
						t.Fatal("revoked dispatch was retried")
					}
					return
				}
				if change == "waiting" {
					assertWaitNotices(t, run.id, member, 1)
					dbfx.Exec(t, "UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1", f.backup.RuntimeID)
					got := decodeBatchClaim(t, postBatchClaimWithCapabilities(t, testWorkspaceID, []string{f.primary.RuntimeID, f.backup.RuntimeID}, 1, "task-scoped-repos-v1"))
					if len(got.Tasks) != 0 {
						t.Fatal("waiting task was delivered after revocation")
					}
				}
				got := claim()
				if change == "same member" {
					if got == nil || got.ID != run.id || got.ProjectID != project || got.InitiatorID != member {
						t.Fatal("member grant lost the original dispatch")
					}
					return
				}
				if got != nil || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", run.id) != 0 {
					t.Fatal("project task delivered after invocation permission was removed")
				}
				if taskStatus(t, run.id) != "failed" || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", run.id) != 0 {
					t.Fatal("revoked task must settle without a retry")
				}
			})
		}
	}
}

func TestTeamProjectAgentDraftAccess(t *testing.T) {
	for _, entry := range []string{"chat", "run_only", "create_issue"} {
		for _, change := range []string{"archive", "private then shared", "retained member", "after delivery", "before release", "busy queue", "concurrent release"} {
			t.Run(entry+"/"+change, func(t *testing.T) {
				f := newFallbackChat(t, true)
				f.useTrae(t, &f.primary)
				f.recoverPrimary(t)
				project := dbfx.Project(t, "Draft review")
				linkBoardRepository(t, project)
				run := startProjectEntry(t, &f, entry, project, false)
				claim := func() *AgentTaskResponse { return claimProjectWork(t, f.primary.RuntimeID, true) }
				first := claim()
				if first == nil || first.ID != run.id || !first.ProjectHandoff.Valid() {
					t.Fatal("missing original checkout")
				}
				report := startTraeDisconnect(t, *first, testUserID)
				draft := first.ProjectHandoff
				draft.Files = []protocol.ProjectEdit{{Path: "draft.md", Created: true, Content: []byte("in progress")}}
				report.ExecutionRelease.ProjectHandoff = draft
				report.ExecutionRelease.ProjectEditDigest = draft.Digest()
				path := "/api/agents/" + f.agent
				changeAccess := func() {
					t.Helper()
					if change == "archive" {
						for _, action := range []string{"archive", "restore"} {
							handler := testHandler.ArchiveAgent
							if action == "restore" {
								handler = testHandler.RestoreAgent
							}
							testutil.Call(t, handler, withURLParam(newRequest(http.MethodPost, path+"/"+action, nil), "id", f.agent)).Want(http.StatusOK)
						}
						return
					}
					update := func(body map[string]any) {
						t.Helper()
						testutil.Call(t, testHandler.UpdateAgent, withURLParam(newRequest(http.MethodPut, path, body), "id", f.agent)).Want(http.StatusOK)
					}
					if change != "retained member" {
						update(map[string]any{"permission_mode": "private"})
					}
					update(map[string]any{"permission_mode": "public_to", "invocation_targets": []map[string]string{{"target_type": "member", "target_id": uuidToString(f.member.UserID)}}})
				}
				if change == "before release" {
					changeAccess()
				}
				req := newOwnerDaemonRequest(http.MethodPost, "/fail", report)
				req = withURLParam(req, "taskId", run.id)
				if change == "concurrent release" {
					revokeDuringProjectRetry(t, f.agent, run.id, req)
				} else {
					testutil.Call(t, testHandler.FailTask, req).Want(http.StatusOK)
				}
				if change == "before release" || change == "concurrent release" {
					if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE retry_of_task_id=$1", run.id) != 0 {
						t.Fatal("released edits survived interrupted invocation access")
					}
					return
				}
				var child string
				dbfx.QueryRow(t, `SELECT q.id FROM agent_task_queue q JOIN team_task_fallback r ON r.task_id=q.id
					WHERE q.retry_of_task_id=$1 AND q.status='deferred' AND r.project_handoff IS NOT NULL`, run.id).Scan(&child)
				due := func() *AgentTaskResponse {
					dbfx.Exec(t, "UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1", child)
					return claim()
				}
				if change == "after delivery" {
					next := due()
					if next == nil || next.ID != child || next.ProjectHandoffDigest != draft.Digest() {
						t.Fatal("expected deferred delivery")
					}
					changeAccess()
					req := newOwnerDaemonRequest(http.MethodPost, "/start", map[string]any{"runtime_id": next.RuntimeID, "dispatched_at": next.DispatchedAt, "capabilities": []string{"project-handoff-v2", "project-autopilot-v1", "project-chat-v1"}})
					testutil.Call(t, testHandler.StartTask, withURLParam(req, "taskId", child)).Want(http.StatusConflict)
				} else {
					if change == "busy queue" {
						// Hold the queue row through both permission changes. The
						// immediate sweep skips it, so the next poll must retire it.
						tx, err := testPool.Begin(t.Context())
						if err != nil {
							t.Fatal(err)
						}
						defer tx.Rollback(t.Context())
						if _, err := tx.Exec(t.Context(), "SELECT id FROM agent_task_queue WHERE id=$1 FOR UPDATE", child); err != nil {
							t.Fatal(err)
						}
						changeAccess()
						if taskStatus(t, child) != "deferred" || dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND invocation_revoked", child) != 1 {
							t.Fatal("busy dispatch did not retain revocation")
						}
						if err := tx.Commit(t.Context()); err != nil {
							t.Fatal(err)
						}
					} else {
						changeAccess()
					}
					next := due()
					if change == "retained member" {
						if next == nil || next.ID != child || next.ProjectHandoffDigest != draft.Digest() {
							t.Fatal("continuously authorized member lost pending edits")
						}
						return
					}
					if next != nil {
						t.Fatal("new authorization revived a previous handoff")
					}
				}
				if state := taskStatus(t, child); state != "failed" && state != "cancelled" {
					t.Fatalf("old dispatch left %s", state)
				}
				if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE root_task_id=$1 AND (project_handoff IS NOT NULL OR release_project IS NOT NULL)", run.id) != 0 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", child) != 0 {
					t.Fatal("old handoff or token survived revocation")
				}
				fresh := startProjectEntry(t, &f, entry, project, false)
				if next := claim(); next == nil || next.ID != fresh.id || next.ProjectHandoffDigest != "" || next.PriorWorkDir != "" || next.PriorSessionID != "" {
					t.Fatal("independent work did not start cleanly")
				}
			})
		}
	}
}

// Hold the owner edit open until retry planning reaches the enqueue lock.
// The new task must observe the intervening decision in its own statement.
func revokeDuringProjectRetry(t *testing.T, agent, task string, request *http.Request) {
	t.Helper()
	ctx := t.Context()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var holder int
	defer tx.Rollback(ctx)
	if err := tx.QueryRow(ctx, "SELECT pg_backend_pid() FROM agent WHERE id=$1 AND workspace_id=$2 FOR UPDATE", agent, testWorkspaceID).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	response := httptest.NewRecorder()
	go func() {
		defer close(done)
		testHandler.FailTask(response, request)
	}()
	defer func() { _ = tx.Rollback(ctx); <-done }()
	waitForWaiterPIDBlockedBy(t, holder, 5*time.Second)
	if _, err := tx.Exec(ctx, "UPDATE agent SET permission_mode='private' WHERE id=$1", agent); err != nil {
		t.Fatal(err)
	}
	revoked, err := testHandler.Queries.WithTx(tx).RevokeTeamProjectInvocations(ctx, db.RevokeTeamProjectInvocationsParams{AgentID: parseUUID(agent), WorkspaceID: parseUUID(testWorkspaceID)})
	if err != nil || len(revoked) != 1 || uuidToString(revoked[0]) != task {
		t.Fatalf("revoke active dispatch: %v, %v", revoked, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if response.Code != http.StatusOK {
		t.Fatalf("failure report returned %d", response.Code)
	}
}
