package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func traceRequest(id string) *http.Request {
	return withURLParam(newRequest(http.MethodGet, "/api/team/v1/tasks/"+id+"/fallback", nil), "taskId", id)
}

func readFallbackTrace(t *testing.T, req *http.Request, status int, forbidden ...string) []fallbackTraceAttempt {
	t.Helper()
	w := httptest.NewRecorder()
	testHandler.GetTeamFallbackTrace(w, req)
	if w.Code != status || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
	}
	for _, v := range forbidden {
		if strings.Contains(w.Body.String(), v) {
			t.Fatalf("unexpected %q in %s", v, w.Body.String())
		}
	}
	if status != 200 {
		return nil
	}
	var result struct {
		Attempts []fallbackTraceAttempt `json:"attempts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Attempts == nil {
		t.Fatalf("invalid trace: %s", w.Body.String())
	}
	return result.Attempts
}

func TestTeamFallbackTraceSelectedAndRevoked(t *testing.T) {
	f := newNativeFallback(t, true)
	owner, _ := createEphemeralMember(t, testWorkspaceID, "trace-runtime", "member")
	dbfx.Exec(t, `UPDATE agent_runtime SET owner_id=$2, visibility='private',shared_with=ARRAY[$3::uuid], custom_name='Alternate' WHERE id=$1`, f.backup.RuntimeID, owner, testUserID)
	task := f.assign(t, f.backup)
	f.recoverPrimary(t)
	dbfx.Exec(t, `UPDATE team_agent_fallback SET rows=rows-1,version=version+1 WHERE agent_id=$1`, f.agent)
	got := readFallbackTrace(t, traceRequest(task.id), 200, f.primary.Model, "Primary", f.primary.RuntimeID, f.backup.RuntimeID, owner, "candidates")
	if len(got) != 1 || got[0].Attempt != 1 || got[0].Status != "queued" || got[0].Selection == nil ||
		got[0].Selection.Row != 2 || got[0].Selection.Model != f.backup.Model ||
		got[0].Selection.ThinkingLevel != f.backup.ThinkingLevel || got[0].Selection.CustomName != "Alternate" {
		t.Fatalf("unexpected selection %+v", got)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status='failed', failure_reason='agent_error.provider_quota_limit', error='private@example.test' WHERE id=$1`, task.id)
	got = readFallbackTrace(t, traceRequest(task.id), 200, "private@example.test", "provider_quota_limit")
	if len(got) != 1 || got[0].Reason != "quota" {
		t.Fatal(got)
	}
	dbfx.Exec(t, `UPDATE agent_runtime SET shared_with='{}' WHERE id=$1`, f.backup.RuntimeID)
	got = readFallbackTrace(t, traceRequest(task.id), 200, "Backup", "Alternate", f.backup.Model, f.backup.RuntimeID, f.backup.ThinkingLevel, "row", "reason", "quota", "private@example.test")
	if len(got) != 1 || got[0].Selection != nil {
		t.Fatal(got)
	}
}

func TestTeamFallbackTraceWaiting(t *testing.T) {
	f := newNativeFallback(t, true)
	dbfx.Exec(t, `UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1`, f.backup.RuntimeID)
	task := f.assign(t, f.primary)
	got := readFallbackTrace(t, traceRequest(task.id), 200, "reason", "Primary", "Backup", f.primary.Model, f.backup.Model)
	if len(got) != 1 || !got[0].Waiting || got[0].Selection != nil {
		t.Fatal(got)
	}
}

func TestTeamFallbackTraceAuthorization(t *testing.T) {
	f := newFallbackChat(t, true)
	task := f.send(t, "Trace", f.backup)
	readFallbackTrace(t, traceRequest(task.id), 404, f.backup.Model)
	request := func() *http.Request { return asUser(traceRequest(task.id), uuidToString(f.member.UserID)) }
	readFallbackTrace(t, request(), 200)
	req := request()
	req.Header.Set("X-Actor-Source", "task_token")
	readFallbackTrace(t, req, 403)
	req = request()
	readFallbackTrace(t, req.WithContext(middleware.WithPersonalAccessToken(req.Context(), middleware.PATAuth{})), 403)
	req = request()
	req.Header.Set("X-Workspace-ID", uuid.NewString())
	readFallbackTrace(t, req, 404)
	readFallbackTrace(t, asUser(traceRequest(task.id), uuid.NewString()), 404)
	withFeatureFlag(t, testHandler, featureflags.TeamFallback, false)
	readFallbackTrace(t, request(), 404)
}

func TestTeamFallbackTracePrivateProject(t *testing.T) {
	f := newNativeFallback(t, true)
	project := newPrivateProjectFixture(t)
	id := dbfx.Task(t, f.agent, testutil.Cols{"issue_id": project.secretIssue, "runtime_id": f.primary.RuntimeID})
	readFallbackTrace(t, asUser(traceRequest(id), project.outsider), 404)
	if got := readFallbackTrace(t, asUser(traceRequest(id), project.insider), 200); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestTeamFallbackTraceRetry(t *testing.T) {
	f := newNativeFallback(t, true)
	f.useTrae(t, &f.primary)
	f.recoverPrimary(t)
	task := f.assign(t, f.primary)
	report := startScratchDisconnect(t, f.deliver(t, task, f.primary, false), testUserID)
	if _, _, err := testHandler.TaskService.FailTaskWithTransition(t.Context(), parseUUID(task.id), report); err != nil {
		t.Fatal(err)
	}
	var retry string
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE retry_of_task_id=$1`, task.id).Scan(&retry)
	got := readFallbackTrace(t, traceRequest(retry), 200, f.backup.Model, task.id, "stream disconnected", report.FailureReason)
	if len(got) != 2 || got[0].Attempt != 2 || got[0].Status != "deferred" || got[1].Attempt != 1 || got[1].Status != "failed" ||
		got[0].Reason != "" || got[1].Reason != "transient" {
		t.Fatal(got)
	}
	dbfx.Exec(t, `UPDATE team_task_fallback SET root_task_id=task_id WHERE task_id=$1`, retry)
	if got := readFallbackTrace(t, traceRequest(retry), 200); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestTeamFallbackTraceFailureReasons(t *testing.T) {
	f := newNativeFallback(t, true)
	task := f.assign(t, f.backup)
	for _, tc := range []struct {
		code    string
		started bool
		want    string
	}{
		{"runtime_offline", false, "offline"},
		{"login_expired", false, "login_expired"},
		{"login_expired", true, ""},
		{"agent_error.provider_auth_or_access", true, ""},
		{"agent_error.provider_capacity_or_rate_limit", true, "transient"},
		{"agent_error.provider_server_error", true, "transient"},
		{"unknown@private.test", true, ""},
	} {
		dbfx.Exec(t, `UPDATE agent_task_queue SET status='failed', failure_reason=$2,
			started_at=CASE WHEN $3 THEN now() ELSE NULL END WHERE id=$1`, task.id, tc.code, tc.started)
		got := readFallbackTrace(t, traceRequest(task.id), 200, "unknown@private.test", "agent_error.", "runtime_offline")
		if len(got) != 1 || got[0].Reason != tc.want {
			t.Fatalf("failure %q started=%v: %+v", tc.code, tc.started, got)
		}
	}
}
