package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func fallbackAPIFixture(t *testing.T) (string, []teamfallback.Row) {
	t.Helper()
	if testHandler == nil {
		t.Skip("database not available")
	}
	withFeatureFlag(t, testHandler, featureflags.TeamFallback, true)
	cache := withModelListStores(t)
	rows := []teamfallback.Row{
		{RuntimeID: dbfx.Runtime(t, "First", testutil.Cols{"provider": "codex"}), Model: "gpt-test", ThinkingLevel: "low"},
		{RuntimeID: dbfx.Runtime(t, "Second", testutil.Cols{"provider": "claude"}), Model: "claude-test", ThinkingLevel: "high"},
	}
	for _, row := range rows {
		models := []ModelEntry{{ID: row.Model, Thinking: &ModelThinking{SupportedLevels: []ThinkingLevel{{Value: row.ThinkingLevel}}}}}
		if err := cache.Put(context.Background(), row.RuntimeID, models, nil, true); err != nil {
			t.Fatal(err)
		}
	}
	id := dbfx.Agent(t, "Fallback API", rows[0].RuntimeID, testutil.Cols{"model": rows[0].Model, "thinking_level": rows[0].ThinkingLevel})
	dbfx.Cleanup(t, "DELETE FROM team_agent_fallback WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, id)
	return id, rows
}

func callFallbackAPI(t *testing.T, id, method string, body any, status int) fallbackConfig {
	t.Helper()
	req := withURLParam(newRequest(method, "/api/team/v1/agents/"+id+"/fallback", body), "agentId", id)
	w := httptest.NewRecorder()
	testHandler.TeamFallbackConfig(w, req)
	if w.Code != status {
		t.Fatalf("%s: got %d, want %d: %s", method, w.Code, status, w.Body.String())
	}
	var result fallbackConfig
	if status == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func TestTeamFallbackAPILegacy(t *testing.T) {
	id, rows := fallbackAPIFixture(t)
	get := func(version int64, want []teamfallback.Row) {
		t.Helper()
		got := callFallbackAPI(t, id, "GET", nil, 200)
		if got.Version != version || !slices.Equal(got.Rows, want) {
			t.Fatalf("got %+v, want v%d %+v", got, version, want)
		}
	}
	get(0, rows[:1])
	pinned := dbfx.Task(t, id, testutil.Cols{"runtime_id": rows[0].RuntimeID, "issue_id": dbfx.Issue(t, "Pinned"), "context": testutil.Raw(`'{"team_fallback":true}'::jsonb`)})
	ordinary := dbfx.Task(t, id, testutil.Cols{"runtime_id": rows[0].RuntimeID, "issue_id": dbfx.Issue(t, "Ordinary")})
	reversed := []teamfallback.Row{rows[1], rows[0]}
	saved := callFallbackAPI(t, id, "PUT", fallbackConfig{Rows: reversed}, 200)
	if saved.Version != 1 || !slices.Equal(saved.Rows, reversed) {
		t.Fatal(saved)
	}
	callFallbackAPI(t, id, "PUT", fallbackConfig{Rows: rows}, 409)
	get(1, reversed)
	legacy := func(body any, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		testHandler.UpdateAgent(w, withURLParam(newRequest(http.MethodPatch, "/api/agents/"+id, body), "id", id))
		if w.Code != status {
			t.Fatalf("legacy: %d %s", w.Code, w.Body.String())
		}
		if status == 409 {
			var got struct {
				Reason string `json:"reason_code"`
			}
			if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Reason != "agent_fallback_web_required" {
				t.Fatal(w.Body.String())
			}
		}
	}
	legacy(map[string]any{"name": "Renamed", "runtime_id": rows[1].RuntimeID, "model": rows[1].Model, "thinking_level": "high"}, 200)
	withFeatureFlag(t, testHandler, featureflags.TeamFallback, false)
	callFallbackAPI(t, id, "GET", nil, 404)
	callFallbackAPI(t, id, "PUT", saved, 404)
	for _, body := range []map[string]any{{"name": "Rejected", "MODEL": ""}, {"runtime_id": rows[0].RuntimeID}, {"thinking_level": nil}, {"mcp_config": nil}, {"runtime_config": map[string]any{}}} {
		legacy(body, 409)
	}
	var name string
	var first teamfallback.Row
	dbfx.QueryRow(t, "SELECT name,runtime_id,model,thinking_level FROM agent WHERE workspace_id=$1 AND id=$2", testWorkspaceID, id).Scan(&name, &first.RuntimeID, &first.Model, &first.ThinkingLevel)
	if name != "Renamed" || first != rows[1] {
		t.Fatalf("unexpected native projection %s %+v", name, first)
	}
	tasks := taskRuntimes(t, pinned, ordinary)
	if tasks[pinned] != rows[0].RuntimeID || tasks[ordinary] != rows[1].RuntimeID {
		t.Fatal(tasks)
	}
	withFeatureFlag(t, testHandler, featureflags.TeamFallback, true)
	get(1, reversed)
	callFallbackAPI(t, id, "PUT", fallbackConfig{Version: 1, Rows: rows[:1]}, 200)
	get(2, rows[:1])
	legacy(map[string]any{"runtime_id": rows[1].RuntimeID, "model": "", "thinking_level": ""}, 200)
	get(3, []teamfallback.Row{{RuntimeID: rows[1].RuntimeID}})
	if taskRuntimes(t, pinned)[pinned] != rows[0].RuntimeID {
		t.Fatal("routed task moved after removing alternates")
	}
}

func TestTeamFallbackAPIValidation(t *testing.T) {
	id, rows := fallbackAPIFixture(t)
	for _, body := range []any{
		map[string]any{"rows": rows},
		fallbackConfig{},
		fallbackConfig{Rows: []teamfallback.Row{rows[0], rows[0]}},
		fallbackConfig{Rows: []teamfallback.Row{{RuntimeID: "bad"}}},
		fallbackConfig{Rows: []teamfallback.Row{{RuntimeID: rows[0].RuntimeID, Model: "unknown"}}},
		fallbackConfig{Rows: []teamfallback.Row{{RuntimeID: rows[0].RuntimeID, Model: rows[0].Model, ThinkingLevel: "high"}}},
	} {
		callFallbackAPI(t, id, "PUT", body, 400)
	}
	dbfx.Exec(t, "UPDATE agent SET custom_env='{\"KEY\":\"example\"}' WHERE id=$1", id)
	callFallbackAPI(t, id, "PUT", fallbackConfig{Rows: rows}, 400)
	dbfx.Exec(t, "UPDATE agent SET custom_env='{}' WHERE id=$1", id)
	saved := callFallbackAPI(t, id, "PUT", fallbackConfig{Rows: rows}, 200)
	other := dbfx.User(t, "Other", uuid.NewString()+"@example.org")
	dbfx.Member(t, testWorkspaceID, other, "member")
	dbfx.Exec(t, "UPDATE agent_runtime SET owner_id=$1 WHERE id=$2", other, rows[1].RuntimeID)
	partial := callFallbackAPI(t, id, "GET", nil, 200)
	if partial.Version != saved.Version || partial.UnavailableRows != 1 || !slices.Equal(partial.Rows, rows[:1]) {
		t.Fatal(partial)
	}
	callFallbackAPI(t, id, "PUT", saved, 403)
	callFallbackAPI(t, id, "PUT", partial, 400)
	callFallbackAPI(t, id, "PUT", fallbackConfig{Rows: partial.Rows}, 409)
	partial.UnavailableRows = 0
	repaired := callFallbackAPI(t, id, "PUT", partial, 200)
	if repaired.Version != saved.Version+1 || !slices.Equal(repaired.Rows, partial.Rows) {
		t.Fatal(repaired)
	}
	dbfx.Exec(t, "UPDATE agent_runtime SET owner_id=$1 WHERE id=$2", other, rows[0].RuntimeID)
	callFallbackAPI(t, id, "GET", nil, 403)
	req := withURLParam(newRequest("GET", "/", nil), "agentId", id)
	req.Header.Set("X-User-ID", other)
	testutil.Call(t, testHandler.TeamFallbackConfig, req).Want(403)
	req.Header.Set("X-User-ID", testUserID)
	req.Header.Set("X-Actor-Source", "task_token")
	testutil.Call(t, testHandler.TeamFallbackConfig, req).Want(403)
	req.Header.Del("X-Actor-Source")
	req.Header.Del("X-User-ID")
	testutil.Call(t, testHandler.TeamFallbackConfig, req).Want(401)
}

func TestTeamFallbackAPIDeletedAlternateAndMergedPrimary(t *testing.T) {
	id, rows := fallbackAPIFixture(t)
	rows = append(rows, teamfallback.Row{RuntimeID: rows[0].RuntimeID})
	saved := callFallbackAPI(t, id, "PUT", fallbackConfig{Rows: rows}, 200)
	dbfx.Exec(t, "DELETE FROM agent_runtime WHERE workspace_id=$1 AND id=$2", testWorkspaceID, rows[1].RuntimeID)
	got := callFallbackAPI(t, id, "GET", nil, 200)
	if got.Version != saved.Version || got.UnavailableRows != 1 || !slices.Equal(got.Rows, []teamfallback.Row{rows[0], rows[2]}) {
		t.Fatal(got)
	}
	callFallbackAPI(t, id, "PUT", saved, 403)
	replacement := dbfx.Runtime(t, "Merged", testutil.Cols{"provider": "codex"})
	dbfx.Exec(t, "UPDATE agent SET runtime_id=$1, model=NULL, thinking_level=NULL WHERE workspace_id=$2 AND id=$3", replacement, testWorkspaceID, id)
	dbfx.Exec(t, "DELETE FROM agent_runtime WHERE workspace_id=$1 AND id=$2", testWorkspaceID, rows[0].RuntimeID)
	got = callFallbackAPI(t, id, "GET", nil, 200)
	if got.Version != saved.Version || got.UnavailableRows != 2 || !slices.Equal(got.Rows, []teamfallback.Row{{RuntimeID: replacement}}) {
		t.Fatal(got)
	}
	callFallbackAPI(t, id, "PUT", fallbackConfig{Version: got.Version, Rows: got.Rows}, 200)
}

func TestTeamFallbackAPIManagerVisibility(t *testing.T) {
	id, rows := fallbackAPIFixture(t)
	callFallbackAPI(t, id, "PUT", fallbackConfig{Rows: rows}, 200)
	admin := dbfx.User(t, "Admin", uuid.NewString()+"@example.org")
	dbfx.Member(t, testWorkspaceID, admin, "admin")
	req := withURLParam(newRequest("GET", "/", nil), "agentId", id)
	req.Header.Set("X-User-ID", admin)
	testutil.Call(t, testHandler.TeamFallbackConfig, req).Want(403)
	dbfx.Exec(t, "UPDATE agent SET permission_mode='public_to',visibility='workspace' WHERE workspace_id=$1 AND id=$2", testWorkspaceID, id)
	testutil.Call(t, testHandler.TeamFallbackConfig, req).Want(403)
	dbfx.Exec(t, "UPDATE agent_runtime SET visibility='public' WHERE workspace_id=$1 AND id=$2", testWorkspaceID, rows[0].RuntimeID)
	w := httptest.NewRecorder()
	testHandler.TeamFallbackConfig(w, req)
	var got fallbackConfig
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.UnavailableRows != 1 || !slices.Equal(got.Rows, rows[:1]) ||
		strings.Contains(w.Body.String(), rows[1].RuntimeID) || strings.Contains(w.Body.String(), rows[1].Model) {
		t.Fatal(w.Code, w.Body.String())
	}
	if full := callFallbackAPI(t, id, "GET", nil, 200); full.UnavailableRows != 0 || !slices.Equal(full.Rows, rows) {
		t.Fatal(full)
	}
}

func TestTeamFallbackAPILegacyRace(t *testing.T) {
	id, rows := fallbackAPIFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "SELECT id FROM agent WHERE workspace_id=$1 AND id=$2 FOR UPDATE", testWorkspaceID, id); err != nil {
		t.Fatal(err)
	}
	req := withURLParam(newRequest("PATCH", "/", map[string]string{"name": "Stale", "model": "other"}).WithContext(ctx), "id", id)
	done := make(chan int, 1)
	finished := make(chan struct{})
	defer func() { cancel(); <-finished }()
	go func() {
		defer close(finished)
		w := httptest.NewRecorder()
		testHandler.UpdateAgent(w, req)
		done <- w.Code
	}()
	for {
		select {
		case status := <-done:
			t.Fatalf("legacy request returned %d before lock release", status)
		default:
		}
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks l WHERE NOT l.granted AND pg_backend_pid()=ANY(pg_blocking_pids(l.pid)))`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO team_agent_fallback(workspace_id,agent_id,version,rows) VALUES ($1,$2,1,$3)", testWorkspaceID, id, rows); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if status := <-done; status != 409 {
		t.Fatalf("legacy request returned %d", status)
	}
}

func TestTeamFallbackAPIRuntimeLock(t *testing.T) {
	id, rows := fallbackAPIFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "SELECT id FROM agent_runtime WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE", testWorkspaceID, rows[1].RuntimeID); err != nil {
		t.Fatal(err)
	}
	req := withURLParam(newRequest("PUT", "/", fallbackConfig{Rows: rows}).WithContext(ctx), "agentId", id)
	testutil.Call(t, testHandler.TeamFallbackConfig, req).Want(409)
	// The runtime owner must now be able to finish revocation without a lock cycle.
	if _, err := tx.Exec(ctx, "SELECT id FROM agent WHERE workspace_id=$1 AND id=$2 FOR UPDATE NOWAIT", testWorkspaceID, id); err != nil {
		t.Fatal(err)
	}
}

func TestTeamFallbackAPINativeValidation(t *testing.T) {
	id, rows := fallbackAPIFixture(t)
	dbfx.Exec(t, `UPDATE agent SET custom_args='["--permission-mode","dontAsk"]',runtime_id=$1 WHERE id=$2`, rows[1].RuntimeID, id)
	callFallbackAPI(t, id, "PUT", fallbackConfig{Rows: rows[1:]}, 400)
	var versionCount int
	dbfx.QueryRow(t, "SELECT count(*) FROM team_agent_fallback WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, id).Scan(&versionCount)
	if versionCount != 0 {
		t.Fatal("invalid native settings were committed")
	}
}
