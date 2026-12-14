package migrations

import (
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestTeamQuotaWaitMigration(t *testing.T) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("integration test requires Postgres at DATABASE_URL")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`
		CREATE TEMP TABLE team_task_fallback (task_id int, waiting boolean, reason text);
		CREATE TEMP TABLE agent_task_queue (id int, status text);
		INSERT INTO team_task_fallback VALUES (1,true,'initial'),(2,false,'initial'),(3,true,'agent_error.provider_quota_limit');
		INSERT INTO agent_task_queue VALUES (1,'queued'),(2,'queued'),(3,'completed');
	`)
	refuses := func(name string) {
		t.Helper()
		_, err := conn.Exec(ctx, readMigrationFile(t, name))
		var e *pgconn.PgError
		if !errors.As(err, &e) || e.Code != "P0001" {
			t.Fatalf("%s: expected a drain requirement, got %v", name, err)
		}
	}
	const up = "822_team_quota_wait.up.sql"
	const down = "822_team_quota_wait.down.sql"
	refuses(up)
	exec("UPDATE agent_task_queue SET status='cancelled' WHERE id=1; UPDATE agent_task_queue SET status='deferred' WHERE id=3")
	refuses(up)
	exec("UPDATE agent_task_queue SET status='completed' WHERE id=3")
	applyMigrationFile(t, ctx, conn, up)
	exec(`UPDATE team_task_fallback SET waiting=true, quota_wait='{"0":[{"kind":"weekly"}]}' WHERE task_id=2`)
	refuses(down)
	exec("UPDATE agent_task_queue SET status='cancelled' WHERE id=2")
	applyMigrationFile(t, ctx, conn, down)
	applyMigrationFile(t, ctx, conn, up)
}
