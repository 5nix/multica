package handler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func nativeQuotaRead(t *testing.T, workspaceID, userID, runtimeID string) *testutil.Response {
	t.Helper()
	req := newRequestAs(userID, http.MethodGet, "/api/runtimes/"+runtimeID+"/rate-limits", nil)
	req.Header.Set("X-Workspace-ID", workspaceID)
	// Runtime reads check the resolved workspace in the middleware context.
	read := middleware.RequireWorkspaceMember(testHandler.Queries)(http.HandlerFunc(testHandler.GetRuntimeRateLimits))
	return testutil.Call(t, read.ServeHTTP, withURLParam(req, "runtimeId", runtimeID))
}

func wantNativeQuota(t *testing.T, resp *testutil.Response, observed time.Time) {
	t.Helper()
	var result rateLimitsResponse
	resp.Want(http.StatusOK).JSON(&result)
	got := result.RateLimits
	if got == nil || !got.ObservedAt.Equal(observed) || got.PlanType != "pro" ||
		got.Credits == nil || got.Credits.Balance != "240" || len(got.Windows) != 2 ||
		got.Windows[0].UsedPercent == nil || *got.Windows[0].UsedPercent != 72 {
		t.Fatalf("unexpected native snapshot: %+v", got)
	}
}

func wantHiddenNativeQuota(t *testing.T, resp *testutil.Response) {
	t.Helper()
	body := resp.Want(http.StatusNotFound).Text()
	for _, field := range []string{"rate_limits", "credits", "plan_type", "windows"} {
		if strings.Contains(body, field) {
			t.Fatalf("denied response exposed %s: %s", field, body)
		}
	}
}

func TestTeamQuotaCompat_NativeSharingAndRevocation(t *testing.T) {
	runtimeID, taskID := rateLimitFixture(t, "native sharing")
	memberID, _ := createEphemeralMember(t, testWorkspaceID, "quota-recipient", "member")
	observed := time.Now().Add(-time.Minute).Truncate(time.Second)
	reportRateLimits(t, taskID, sampleRateLimits(observed, 72)).Want(http.StatusNoContent)
	read := func(userID string) *testutil.Response {
		return nativeQuotaRead(t, testWorkspaceID, userID, runtimeID)
	}
	wantHiddenNativeQuota(t, read(memberID))
	runtimeSharingPatch(t, runtimeID, testUserID, map[string]any{"shared_with": []string{memberID}}).Want(http.StatusOK)
	wantNativeQuota(t, read(memberID), observed)

	// A runtime reader cannot report on behalf of its daemon.
	req := newRequestAs(memberID, http.MethodPost, "/api/daemon/tasks/"+taskID+"/rate-limits",
		map[string]any{"rate_limits": sampleRateLimits(observed.Add(time.Second), 99)})
	testutil.Call(t, testHandler.ReportTaskRateLimits, withURLParam(req, "taskId", taskID)).Want(http.StatusNotFound)
	wantNativeQuota(t, read(testUserID), observed)

	runtimeSharingPatch(t, runtimeID, testUserID, map[string]any{"visibility": "private"}).Want(http.StatusOK)
	wantHiddenNativeQuota(t, read(memberID))
	wantNativeQuota(t, read(testUserID), observed)
}

func TestTeamQuotaCompat_NativeWorkspaceAndDaemonBinding(t *testing.T) {
	runtimeID, taskID := rateLimitFixture(t, "native binding")
	daemonID := uuid.NewString()
	dbfx.Exec(t, "UPDATE agent_runtime SET daemon_id = $1 WHERE id = $2", daemonID, runtimeID)
	otherWS := dbfx.Workspace(t, "Quota scope", "quota-"+uuid.NewString())
	dbfx.Member(t, otherWS, testUserID, "member")
	observed := time.Now().Add(-time.Minute).Truncate(time.Second)
	report := func(ws, daemon, owner string, at time.Time, used float64) *testutil.Response {
		t.Helper()
		req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/rate-limits",
			map[string]any{"rate_limits": sampleRateLimits(at, used)}, ws, daemon)
		req = req.WithContext(middleware.WithDaemonTokenOwnerID(req.Context(), owner))
		return testutil.Call(t, testHandler.ReportTaskRateLimits, withURLParam(req, "taskId", taskID))
	}
	report(testWorkspaceID, daemonID, testUserID, observed, 72).Want(http.StatusNoContent)
	wantHiddenNativeQuota(t, nativeQuotaRead(t, otherWS, testUserID, runtimeID))
	later := observed.Add(time.Second)
	report(otherWS, daemonID, testUserID, later, 99).Want(http.StatusNotFound)
	report(testWorkspaceID, uuid.NewString(), testUserID, later, 99).Want(http.StatusNotFound)
	report(testWorkspaceID, daemonID, uuid.NewString(), later, 99).Want(http.StatusNotFound)
	wantNativeQuota(t, nativeQuotaRead(t, testWorkspaceID, testUserID, runtimeID), observed)
}
