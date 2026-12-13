package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamQuotaUsage(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	withFeatureFlag(t, testHandler, featureflags.TeamQuota, true)
	ws := dbfx.Workspace(t, "Usage", "usage-"+uuid.NewString()[:8])
	dbfx.Member(t, ws, testUserID, "admin")
	sender := dbfx.User(t, "Sender", uuid.NewString()+"@example.test")
	dbfx.Member(t, ws, sender, "member")
	fx := testutil.New(testPool, ws, testUserID)
	request := func(user string) *http.Request {
		r := newRequest(http.MethodGet, "/api/team/v1/quota/usage", nil)
		r.Header.Set("X-Workspace-ID", ws)
		r.Header.Set("X-User-ID", user)
		return r
	}
	read := middleware.RequireWorkspaceMember(testHandler.Queries)(http.HandlerFunc(testHandler.GetTeamQuotaUsage))
	get := func() []teamQuotaUsageRow {
		t.Helper()
		var body struct {
			Usage []teamQuotaUsageRow `json:"usage"`
		}
		resp := testutil.Call(t, read.ServeHTTP, request(testUserID)).Want(http.StatusOK)
		decoder := json.NewDecoder(resp.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			t.Fatal(err)
		}
		return body.Usage
	}
	if usage := get(); usage == nil || len(usage) != 0 {
		t.Fatalf("expected empty usage array, got %#v", usage)
	}
	testutil.Call(t, read.ServeHTTP, request(sender)).Want(http.StatusForbidden)
	token := request(testUserID)
	token.Header.Set("X-Actor-Source", "task_token")
	token.Header.Set("X-Agent-ID", uuid.NewString())
	testutil.Call(t, read.ServeHTTP, token).Want(http.StatusForbidden)

	runtime := fx.Runtime(t, "Usage runtime")
	first := fx.Agent(t, "First", runtime)
	second := fx.Agent(t, "Second", runtime)
	record := func(task, model string, input, output int) {
		t.Helper()
		dbfx.Insert(t, "task_usage", testutil.Cols{
			"task_id": task, "provider": "test", "model": model,
			"input_tokens": input, "output_tokens": output,
		})
	}
	attempt := func(agent, source, user string) string {
		t.Helper()
		return fx.Task(t, agent, testutil.Cols{
			"status": "completed", "runtime_id": runtime, "originator_source": source,
			"originator_user_id": user, "accountable_user_id": user,
		})
	}
	task := attempt(first, "direct_human", sender)
	record(task, "a", 10, 3)
	record(task, "b", 20, 2)
	record(fx.Task(t, first, testutil.Cols{"status": "failed", "runtime_id": runtime, "initiator_user_id": sender}), "a", 1, 4)
	record(attempt(second, "direct_human", sender), "a", 7, 8)
	other := dbfx.User(t, "Other", uuid.NewString()+"@example.test")
	dbfx.Member(t, ws, other, "member")
	record(attempt(first, "direct_human", other), "a", 12, 6)
	automated := attempt(first, "trigger_owner", sender)
	record(automated, "a", 2, 1)
	for _, parent := range []string{task, automated} {
		child := fx.Task(t, second, testutil.Cols{
			"status": "completed", "runtime_id": runtime, "originator_source": "delegation",
			"originator_user_id": sender, "accountable_user_id": sender, "delegated_from_task_id": parent,
		})
		record(child, "a", 4, 2)
	}
	record(fx.Task(t, first, testutil.Cols{"status": "completed", "runtime_id": runtime}), "a", 3, 4)
	foreign := dbfx.Agent(t, "Foreign", handlerTestRuntimeID(t))
	record(dbfx.Task(t, foreign, testutil.Cols{"status": "completed", "runtime_id": handlerTestRuntimeID(t)}), "a", 999, 999)

	want := map[string]teamQuotaUsageRow{
		other + first:   {other, "Other", first, "First", 12, 6},
		sender + first:  {sender, "Sender", first, "First", 31, 9},
		sender + second: {sender, "Sender", second, "Second", 11, 10},
		second:          {AgentID: second, AgentName: "Second", InputTokens: 4, OutputTokens: 2},
		first:           {AgentID: first, AgentName: "First", InputTokens: 5, OutputTokens: 5},
	}
	for _, row := range get() {
		key := row.UserID + row.AgentID
		if expected, found := want[key]; !found || row != expected {
			t.Fatalf("unexpected usage row %+v", row)
		}
		delete(want, key)
	}
	if len(want) != 0 {
		t.Fatalf("missing usage rows %+v", want)
	}
}
