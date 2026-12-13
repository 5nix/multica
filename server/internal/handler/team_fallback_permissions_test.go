package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamquota"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func newNativeFallbackWithCleanup(t *testing.T) nativeFallbackFixture {
	t.Helper()
	f := newNativeFallback(t, true)
	dbfx.Cleanup(t, `DELETE FROM team_task_fallback WHERE workspace_id=$1 AND agent_id=$2`, testWorkspaceID, f.agent)
	return f
}

func TestTeamFallbackNativeIssueMention(t *testing.T) {
	f := newNativeFallbackWithCleanup(t)
	issue := createIssueForTest(t, map[string]any{"title": "Mention fallback", "status": "todo"})
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id=$1`, issue.ID)
	dbfx.Cleanup(t, `DELETE FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, issue.ID, f.agent)
	dbfx.Cleanup(t, `DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2`, testWorkspaceID, f.agent)
	req := newRequest(http.MethodPost, "/api/issues/"+issue.ID+"/comments", map[string]any{
		"content": "[@Fallback](mention://agent/" + f.agent + ") please review",
	})
	var posted CommentResponse
	testutil.Call(t, testHandler.CreateComment, withURLParam(req, "id", issue.ID)).Want(http.StatusCreated).JSON(&posted)
	if n := taskCountFor(t, issue.ID, f.agent); n != 1 {
		t.Fatalf("mention queued %d tasks, want one", n)
	}
	task := nativeFallbackTask{issue: issue.ID}
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue
		WHERE issue_id=$1 AND agent_id=$2 AND trigger_comment_id=$3 AND runtime_id=$4 AND status='queued'`,
		issue.ID, f.agent, posted.ID, f.backup.RuntimeID).Scan(&task.id)
	f.deliver(t, task, f.backup, false)
}

func TestTeamFallbackNativeQuota(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      string
		age         time.Duration
		skipPrimary bool
	}{
		{"exhausted", "rejected", 0, true},
		{"unknown", "unknown", 0, false},
		{"expired", "rejected", teamquota.MaxAge + time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeFallbackWithCleanup(t)
			f.recoverPrimary(t)
			observed := time.Now().UTC().Add(-tc.age)
			snapshot := map[string]any{
				"source": "native", "observed_at": observed,
				"windows": []map[string]any{{"kind": "weekly", "status": tc.status, "used_percent": 100}},
			}
			dbfx.Exec(t, `INSERT INTO runtime_rate_limit(runtime_id, workspace_id, snapshot, observed_at)
				VALUES ($1,$2,$3,$4)`, f.primary.RuntimeID, testWorkspaceID, snapshot, observed)
			dbfx.Cleanup(t, `DELETE FROM runtime_rate_limit WHERE runtime_id=$1 AND workspace_id=$2`, f.primary.RuntimeID, testWorkspaceID)
			want := f.primary
			if tc.skipPrimary {
				want = f.backup
			}
			task := f.assign(t, want)
			f.deliver(t, task, want, false)
		})
	}
}

func TestTeamFallbackNativeBackupGrantRevoked(t *testing.T) {
	f := newNativeFallbackWithCleanup(t)
	owner, _ := createEphemeralMember(t, testWorkspaceID, "backup-owner", "member")
	runtimeID := f.backup.RuntimeID
	dbfx.Exec(t, `UPDATE agent_runtime SET owner_id=$2, shared_with=ARRAY[$3::uuid] WHERE id=$1`, runtimeID, owner, testUserID)
	task := f.assign(t, f.backup)

	// Leave the task queued so claim must recheck the live grant.
	dbfx.Exec(t, `UPDATE agent_runtime SET shared_with='{}' WHERE id=$1`, runtimeID)
	req := newRequestAs(owner, http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil)
	var resp struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, testHandler.ClaimTaskByRuntime, withURLParam(req, "runtimeId", runtimeID)).Want(http.StatusOK).JSON(&resp)
	if resp.Task != nil {
		t.Fatalf("backup delivered task %s after grant revocation", resp.Task.ID)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM task_token WHERE task_id=$1`, task.id); n != 0 {
		t.Fatalf("issued %d tokens after grant revocation", n)
	}
}
