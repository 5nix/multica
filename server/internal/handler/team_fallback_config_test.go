package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type fallbackConfigFixture struct {
	table, id, task string
	rows            []teamfallback.Row
}

func newFallbackConfigFixture(t *testing.T) fallbackConfigFixture {
	t.Helper()
	schema := pgx.Identifier{"config_" + uuid.NewString()}.Sanitize()
	dbfx.Exec(t, "CREATE SCHEMA "+schema)
	t.Cleanup(func() {
		if _, err := testPool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	f := fallbackConfigFixture{table: schema + ".config"}
	dbfx.Exec(t, "CREATE TABLE "+f.table+" (workspace uuid, agent uuid, version bigint, candidates jsonb, PRIMARY KEY(workspace,agent))")
	first := dbfx.Runtime(t, "Primary", testutil.Cols{"provider": "codex"})
	second := dbfx.Runtime(t, "Alternate", testutil.Cols{"provider": "claude", "visibility": "public"})
	f.rows = []teamfallback.Row{{RuntimeID: first, Model: "gpt-test", ThinkingLevel: "low"}, {RuntimeID: second, Model: "claude-test", ThinkingLevel: "high"}}
	f.id = dbfx.Agent(t, "Original", first, testutil.Cols{"model": "gpt-test", "thinking_level": "low"})
	f.task = dbfx.Task(t, f.id, testutil.Cols{"runtime_id": first, "issue_id": dbfx.Issue(t, "Pinned task")})
	dbfx.Exec(t, "INSERT INTO "+f.table+" VALUES ($1,$2,0,$3)", testWorkspaceID, f.id, f.rows[:1])
	return f
}

func (f fallbackConfigFixture) targets(ctx context.Context, q *db.Queries) (map[string]fallbackTarget, error) {
	targets := map[string]fallbackTarget{}
	for _, row := range f.rows {
		rt, err := q.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: parseUUID(row.RuntimeID), WorkspaceID: parseUUID(testWorkspaceID)})
		if err != nil {
			return nil, err
		}
		thinking := &ModelThinking{SupportedLevels: []ThinkingLevel{{Value: row.ThinkingLevel}}}
		targets[row.RuntimeID] = fallbackTarget{runtime: rt, models: []ModelEntry{{ID: row.Model, Thinking: thinking}}}
	}
	return targets, nil
}

// The test adapter only persists a native projection, a versioned list and
// legacy renames. No production route, migration or queue writer is installed.
func (f fallbackConfigFixture) edit(ctx context.Context, tx pgx.Tx, user string, expected int64, rows []teamfallback.Row, body string) error {
	q := db.New(tx)
	a, err := q.GetAgentForUpdate(ctx, parseUUID(f.id))
	if err != nil {
		return err
	}
	if a.WorkspaceID != parseUUID(testWorkspaceID) {
		return errFallbackForbidden
	}
	member := func(id pgtype.UUID) (db.Member, error) {
		m, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: id, WorkspaceID: a.WorkspaceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return m, errFallbackForbidden
		}
		return m, err
	}
	actor, err := member(parseUUID(user))
	if err != nil {
		return err
	}
	if !fallbackManager(a, actor) {
		return errFallbackForbidden
	}
	var version int64
	var stored []teamfallback.Row
	if err := tx.QueryRow(ctx, "SELECT version,candidates FROM "+f.table+" WHERE workspace=$1 AND agent=$2", a.WorkspaceID, a.ID).Scan(&version, &stored); err != nil {
		return err
	}
	if body != "" {
		var req UpdateAgentRequest
		raw, err := decodeJSONBodyWithRawFields(strings.NewReader(body), &req)
		if err != nil {
			return err
		}
		if err := guardFallbackLegacy(a, actor, stored, &req, raw); err != nil {
			return err
		}
		if req.RuntimeID != nil || req.ThinkingLevel != nil || req.Model != nil || req.ServiceTier != nil {
			return errors.New("legacy execution branch reached")
		}
		if req.Name != nil {
			_, err = tx.Exec(ctx, "UPDATE agent SET name=$1 WHERE workspace_id=$2 AND id=$3", *req.Name, a.WorkspaceID, a.ID)
		}
		return err
	}
	owner, err := member(a.OwnerID)
	if err != nil {
		return err
	}
	targets, err := f.targets(ctx, q)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return errFallbackInvalid
	}
	primary := rows[0]
	if err := validateFallbackSave(a, actor, owner, version, expected, primary, rows, targets); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE agent SET runtime_id=$1,model=$2,thinking_level=$3 WHERE workspace_id=$4 AND id=$5", primary.RuntimeID, primary.Model, primary.ThinkingLevel, a.WorkspaceID, a.ID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE "+f.table+" SET version=version+1,candidates=$1 WHERE workspace=$2 AND agent=$3", rows, a.WorkspaceID, a.ID)
	return err
}

func (f fallbackConfigFixture) save(ctx context.Context, user string, expected int64, rows []teamfallback.Row, body string) error {
	return pgx.BeginFunc(ctx, testPool, func(tx pgx.Tx) error { return f.edit(ctx, tx, user, expected, rows, body) })
}

func (f fallbackConfigFixture) check(t *testing.T, name string, version int64, rows []teamfallback.Row) {
	t.Helper()
	var gotName, runtime, status string
	var primary teamfallback.Row
	var gotVersion int64
	var gotRows []teamfallback.Row
	dbfx.QueryRow(t, `SELECT a.name,a.runtime_id,a.model,a.thinking_level,c.version,c.candidates,q.runtime_id,q.status
	FROM agent a JOIN `+f.table+` c ON c.workspace=a.workspace_id AND c.agent=a.id
	JOIN agent_task_queue q ON q.agent_id=a.id WHERE a.workspace_id=$1 AND a.id=$2 AND q.id=$3`, testWorkspaceID, f.id, f.task).
		Scan(&gotName, &primary.RuntimeID, &primary.Model, &primary.ThinkingLevel, &gotVersion, &gotRows, &runtime, &status)
	if gotName != name || primary != rows[0] || gotVersion != version || !slices.Equal(gotRows, rows) || runtime != f.rows[0].RuntimeID || status != "queued" {
		t.Fatalf("unexpected save: %q %+v v%d %+v queue %s %s", gotName, primary, gotVersion, gotRows, runtime, status)
	}
}

func TestTeamFallbackConfigLegacy(t *testing.T) {
	f := newFallbackConfigFixture(t)
	ctx := context.Background()
	if err := f.save(ctx, testUserID, 0, f.rows, ""); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"name":"Renamed"}`, fmt.Sprintf(`{"RUNTIME_ID":%q,"model":"gpt-test","thinking_level":"low","service_tier":""}`, f.rows[0].RuntimeID)} {
		if err := f.save(ctx, testUserID, 0, nil, body); err != nil {
			t.Fatal(err)
		}
		f.check(t, "Renamed", 1, f.rows)
	}
	for _, body := range []string{
		fmt.Sprintf(`{"runtime_id":%q}`, f.rows[1].RuntimeID), `{"model":"other"}`, `{"thinking_level":"high"}`,
		`{"name":"Rejected","model":"other"}`, `{"MODEL":""}`, `{"Runtime_ID":""}`, `{"Thinking_Level":""}`,
		`{"model":"gpt-test","MODEL":""}`, `{"SERVICE_TIER":"fast"}`, `{"Mcp_Config":null}`, `{"Custom_Args":[]}`, `{"runtime_config":{}}`,
	} {
		err := f.save(ctx, testUserID, 0, nil, body)
		if !errors.Is(err, errFallbackWeb) {
			t.Fatalf("%s: %v", body, err)
		}
		w := httptest.NewRecorder()
		writeFallbackWebRequired(w)
		var result map[string]string
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || w.Code != 409 || result["reason_code"] != "agent_fallback_web_required" || result["error"] != "请在 Web 端修改此智能体的运行配置" {
			t.Fatal(w.Body.String())
		}
		f.check(t, "Renamed", 1, f.rows)
	}
	other := dbfx.User(t, "Other", uuid.NewString()+"@example.com")
	dbfx.Member(t, testWorkspaceID, other, "member")
	if err := f.save(ctx, other, 0, nil, `{"model":""}`); !errors.Is(err, errFallbackForbidden) {
		t.Fatal(err)
	}
	reversed := []teamfallback.Row{f.rows[1], f.rows[0]}
	if err := f.save(ctx, testUserID, 1, reversed, ""); err != nil {
		t.Fatal(err)
	}
	f.check(t, "Renamed", 2, reversed)
	if err := f.save(ctx, testUserID, 2, reversed[:1], ""); err != nil {
		t.Fatal(err)
	}
	f.check(t, "Renamed", 3, reversed[:1])
	var req UpdateAgentRequest
	raw, err := decodeJSONBodyWithRawFields(strings.NewReader(fmt.Sprintf(`{"runtime_id":%q,"model":"","thinking_level":""}`, f.rows[0].RuntimeID)), &req)
	if err != nil {
		t.Fatal(err)
	}
	a, err := db.New(testPool).GetAgent(ctx, parseUUID(f.id))
	if err != nil {
		t.Fatal(err)
	}
	if err := guardFallbackLegacy(a, db.Member{UserID: a.OwnerID, WorkspaceID: a.WorkspaceID, Role: "member"}, reversed[:1], &req, raw); err != nil || req.RuntimeID == nil || req.Model == nil || req.ThinkingLevel == nil || len(raw) != 3 {
		t.Fatal("single-row update changed", err)
	}
}

func TestTeamFallbackConfigValidation(t *testing.T) {
	f := newFallbackConfigFixture(t)
	ctx := context.Background()
	for _, duplicate := range []teamfallback.Row{f.rows[0], {RuntimeID: f.rows[0].RuntimeID, Model: f.rows[0].Model}} {
		if err := f.save(ctx, testUserID, 0, []teamfallback.Row{f.rows[0], f.rows[1], duplicate}, ""); !errors.Is(err, errFallbackInvalid) {
			t.Fatalf("duplicate runtime and model accepted: %v", err)
		}
	}
	for _, bad := range []teamfallback.Row{
		{RuntimeID: f.rows[1].RuntimeID, Model: "unknown"},
		{RuntimeID: f.rows[1].RuntimeID, Model: "claude-test", ThinkingLevel: "low"},
		{RuntimeID: f.rows[1].RuntimeID, ThinkingLevel: "high"},
	} {
		if err := f.save(ctx, testUserID, 0, []teamfallback.Row{f.rows[0], bad}, ""); !errors.Is(err, errFallbackInvalid) {
			t.Fatal(bad, err)
		}
	}
	q := db.New(testPool)
	a, err := q.GetAgent(ctx, parseUUID(f.id))
	if err != nil {
		t.Fatal(err)
	}
	owner, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: a.OwnerID, WorkspaceID: a.WorkspaceID})
	if err != nil {
		t.Fatal(err)
	}
	targets, err := f.targets(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateFallbackSave(a, owner, owner, 0, 0, f.rows[1], f.rows, targets); !errors.Is(err, errFallbackInvalid) {
		t.Fatal(err)
	}
	for _, set := range []func(*db.Agent){
		func(a *db.Agent) { a.CustomArgs = []byte(`["--example"]`) },
		func(a *db.Agent) { a.CustomArgsSealed = []byte{1} },
		func(a *db.Agent) { a.CustomEnv = []byte(`{"KEY":"example"}`) },
		func(a *db.Agent) { a.CustomEnvSealed = []byte{1} },
		func(a *db.Agent) { a.McpConfig = []byte(`{"servers":["example"]}`) },
		func(a *db.Agent) { a.McpConfigSealed = []byte{1} },
		func(a *db.Agent) { a.ServiceTier = pgtype.Text{String: "fast", Valid: true} },
		func(a *db.Agent) { a.RuntimeConfig = []byte(`{"option":true}`) },
	} {
		next := a
		set(&next)
		if err := validateFallbackSave(next, owner, owner, 0, 0, f.rows[0], f.rows, targets); !errors.Is(err, errFallbackPortable) {
			t.Fatal(err)
		}
	}
	f.check(t, "Original", 0, f.rows[:1])
}

func TestTeamFallbackConfigRevocation(t *testing.T) {
	f := newFallbackConfigFixture(t)
	ctx := context.Background()
	admin := dbfx.User(t, "Manager", uuid.NewString()+"@example.com")
	member := dbfx.Member(t, testWorkspaceID, admin, "admin")
	if err := f.save(ctx, admin, 0, f.rows, ""); !errors.Is(err, errFallbackForbidden) {
		t.Fatal("manager has no access to primary", err)
	}
	dbfx.Exec(t, "UPDATE agent_runtime SET visibility='public' WHERE id=$1 AND workspace_id=$2", f.rows[0].RuntimeID, testWorkspaceID)
	if err := f.save(ctx, admin, 0, f.rows, ""); err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, "UPDATE agent_runtime SET visibility='private',owner_id=$1 WHERE id=$2 AND workspace_id=$3", admin, f.rows[1].RuntimeID, testWorkspaceID)
	for _, user := range []string{admin, testUserID} {
		if err := f.save(ctx, user, 1, f.rows, ""); !errors.Is(err, errFallbackForbidden) {
			t.Fatal("revoked alternate", err)
		}
	}
	dbfx.Exec(t, "DELETE FROM member WHERE id=$1 AND workspace_id=$2", member, testWorkspaceID)
	if err := f.save(ctx, admin, 1, nil, `{"name":"Rejected","model":""}`); !errors.Is(err, errFallbackForbidden) {
		t.Fatal(err)
	}
	f.check(t, "Original", 1, f.rows)
}

func TestTeamFallbackConfigRace(t *testing.T) {
	f := newFallbackConfigFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err := f.edit(ctx, tx, testUserID, 0, f.rows, ""); err != nil {
		t.Fatal(err)
	}
	ready := make(chan int32, 2)
	legacy, stale := make(chan error, 1), make(chan error, 1)
	start := func(done chan error, rows []teamfallback.Row, body string) {
		done <- pgx.BeginFunc(ctx, testPool, func(waiter pgx.Tx) error {
			ready <- int32(waiter.Conn().PgConn().PID())
			return f.edit(ctx, waiter, testUserID, 0, rows, body)
		})
	}
	go start(legacy, nil, `{"name":"Rejected","model":"other"}`)
	go start(stale, f.rows[:1], "")
	var waiters []int32
	for len(waiters) < 2 {
		select {
		case pid := <-ready:
			waiters = append(waiters, pid)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// Observe both blocked sessions before publishing the new configuration.
	for {
		var blocked bool
		if err := tx.QueryRow(ctx, "SELECT cardinality(pg_blocking_pids($1))>0 AND cardinality(pg_blocking_pids($2))>0", waiters[0], waiters[1]).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-legacy; !errors.Is(err, errFallbackWeb) {
		t.Fatal(err)
	}
	if err := <-stale; !errors.Is(err, errFallbackVersion) {
		t.Fatal(err)
	}
	f.check(t, "Original", 1, f.rows)
}
