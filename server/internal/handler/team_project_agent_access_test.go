package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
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
