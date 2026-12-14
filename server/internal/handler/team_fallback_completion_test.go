package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamFallbackCompletionGeneration(t *testing.T) {
	const overflow = "Prompt is too long · the request is ~274931 tokens (limit 200000) but this conversation is only ~1597 tokens — " +
		"the rest is system prompt, tool definitions, and attachment content. A single-exchange conversation cannot be " +
		"compacted; reduce attached files/tools or start with less context."
	for _, scenario := range []string{"stale", "stale overflow", "wrong runtime", "partial", "invalid time", "submicrosecond", "legacy", "current overflow"} {
		t.Run(scenario, func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.recoverPrimary(t)
			task := f.assign(t, f.primary)
			f.deliver(t, task, f.primary, false)
			claim := nativeRelease(t, task)
			startGenerationTask(t, task, claim.RuntimeID, claim.DispatchedAt)
			post := func(body map[string]string, want string) {
				t.Helper()
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.id+"/complete", body)
				var got AgentTaskResponse
				testutil.Call(t, testHandler.CompleteTask, withURLParam(req, "taskId", task.id)).Want(http.StatusOK).JSON(&got)
				if got.Status != want {
					t.Fatalf("got %s, want %s", got.Status, want)
				}
			}
			if scenario == "legacy" {
				post(map[string]string{"output": "original"}, "completed")
				return
			}
			if scenario == "current overflow" {
				post(map[string]string{"output": overflow, "runtime_id": claim.RuntimeID, "dispatched_at": claim.DispatchedAt}, "failed")
				return
			}
			stamp, err := time.Parse(time.RFC3339Nano, claim.DispatchedAt)
			if err != nil {
				t.Fatal(err)
			}
			old := map[string]string{"runtime_id": claim.RuntimeID, "dispatched_at": claim.DispatchedAt, "output": "late", "work_dir": "/tmp/previous", "session_id": "previous"}
			switch scenario {
			case "stale", "stale overflow":
				old["dispatched_at"] = stamp.Add(-time.Minute).Format(time.RFC3339Nano)
				if scenario == "stale overflow" {
					old["output"] = overflow
				}
			case "wrong runtime":
				old["runtime_id"] = f.backup.RuntimeID
			case "partial":
				delete(old, "runtime_id")
			case "invalid time":
				old["dispatched_at"] = "invalid"
			case "submicrosecond":
				old["dispatched_at"] = stamp.Add(time.Nanosecond).Format(time.RFC3339Nano)
			}
			post(old, "running")
			if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND status='running' AND result IS NULL AND session_id IS NULL AND work_dir IS NULL", task.id) != 1 || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", task.id) != 1 {
				t.Fatal("stale report changed current dispatch")
			}
			current := map[string]string{"runtime_id": claim.RuntimeID, "dispatched_at": claim.DispatchedAt, "output": "accepted"}
			post(current, "completed")
			current["output"] = "duplicate"
			post(current, "completed")
			if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND result->>'output'='accepted' AND NOT (result ? 'runtime_id' OR result ? 'dispatched_at')", task.id) != 1 {
				t.Fatal("replay replaced completion or exposed transport metadata")
			}
		})
	}
}
