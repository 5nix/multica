package handler

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamFallbackCreate(t *testing.T) {
	_, rows := fallbackAPIFixture(t)
	body := map[string]any{"runtime_id": rows[0].RuntimeID, "model": rows[0].Model, "thinking_level": rows[0].ThinkingLevel}
	create := func(version int64, want []teamfallback.Row) {
		t.Helper()
		body["name"] = uuid.NewString()
		var created AgentResponse
		testutil.Call(t, testHandler.CreateAgent, newRequest(http.MethodPost, "/api/agents", body)).Want(201).JSON(&created)
		dbfx.Cleanup(t, "DELETE FROM agent WHERE workspace_id=$1 AND id=$2", testWorkspaceID, created.ID)
		dbfx.Cleanup(t, "DELETE FROM team_agent_fallback WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, created.ID)
		got := callFallbackAPI(t, created.ID, http.MethodGet, nil, 200)
		if got.Version != version || !slices.Equal(got.Rows, want) {
			t.Fatalf("got %+v, want v%d %+v", got, version, want)
		}
	}
	create(0, rows[:1])
	body["fallback_rows"] = rows
	create(1, rows)
}

func TestTeamFallbackCreateRejected(t *testing.T) {
	id, rows := fallbackAPIFixture(t)
	name := uuid.NewString()
	body := map[string]any{"name": name, "runtime_id": rows[0].RuntimeID, "model": rows[0].Model, "thinking_level": rows[0].ThinkingLevel}
	request := func(input any) *http.Request {
		body["fallback_rows"] = input
		return newRequest(http.MethodPost, "/api/agents", body)
	}
	reject := func(req *http.Request, status int) {
		t.Helper()
		testutil.Call(t, testHandler.CreateAgent, req).Want(status)
		var exists bool
		dbfx.QueryRow(t, "SELECT EXISTS(SELECT 1 FROM agent WHERE workspace_id=$1 AND name=$2)", testWorkspaceID, name).Scan(&exists)
		if exists {
			t.Fatal("rejected create left an agent behind")
		}
	}
	extra := []any{rows[0], map[string]any{"runtime_id": rows[1].RuntimeID, "model": rows[1].Model, "thinking_level": rows[1].ThinkingLevel, "provider": "claude"}}
	for _, input := range []any{nil, []teamfallback.Row{}, rows[:1], extra, slices.Repeat(rows, 17),
		[]teamfallback.Row{rows[1], rows[0]}, []teamfallback.Row{rows[0], rows[0]},
		[]teamfallback.Row{rows[0], {RuntimeID: rows[1].RuntimeID, Model: "unknown"}},
		[]teamfallback.Row{rows[0], {RuntimeID: rows[1].RuntimeID, Model: rows[1].Model, ThinkingLevel: "low"}},
	} {
		reject(request(input), 400)
	}
	callFallbackAPI(t, id, http.MethodPut, map[string]any{"version": 0, "rows": extra}, 400)
	body["runtime_config"] = map[string]string{"example": "value"}
	reject(request(rows), 400)
	delete(body, "runtime_config")

	req := request(rows)
	req.Header.Set("X-Actor-Source", "task_token")
	reject(req, 403)
	req = request(rows)
	reject(req.WithContext(middleware.WithPersonalAccessToken(req.Context(), middleware.PATAuth{UserID: testUserID})), 403)
	other := dbfx.User(t, "Other", uuid.NewString()+"@example.org")
	dbfx.Member(t, testWorkspaceID, other, "member")
	dbfx.Exec(t, "UPDATE agent_runtime SET owner_id=$1 WHERE id=$2", other, rows[1].RuntimeID)
	reject(request(rows), 403)
	withFeatureFlag(t, testHandler, featureflags.TeamFallback, false)
	reject(request(rows), 404)
}

func TestTeamFallbackRowsLimit(t *testing.T) {
	for _, n := range []int{32, 33} {
		data, err := json.Marshal(make([]teamfallback.Row, n))
		if err != nil {
			t.Fatal(err)
		}
		var rows fallbackRowsInput
		if err := json.Unmarshal(data, &rows); (err == nil) != (n == 32) {
			t.Fatalf("decoding %d rows: %v", n, err)
		}
	}
}
