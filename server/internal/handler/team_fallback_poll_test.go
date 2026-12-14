package handler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
)

type waitRefreshCounter struct {
	service.TxStarter
	begins atomic.Int32
}

func (c *waitRefreshCounter) Begin(ctx context.Context) (pgx.Tx, error) {
	c.begins.Add(1)
	return c.TxStarter.Begin(ctx)
}

func TestTeamFallbackWaitDistinctEvidence(t *testing.T) {
	f := newSharedQuota(t)
	useSharedQuota(f.registry(t))
	waitBackupOffline(t, f.nativeFallbackFixture)
	assign := func() nativeFallbackTask {
		t.Helper()
		task := f.assign(t, f.primary)
		assertWaitNotices(t, task.id, testUserID, 1)
		return task
	}
	// Two identical holds precede a third task whose last observation
	// was older. A replacement collector can report an intermediate sample.
	f.put(t, 204, f.report(time.Minute, 100))
	first, second := assign(), assign()
	dbfx.Exec(t, "DELETE FROM team_quota_probe WHERE runtime_id=$1", f.primary.RuntimeID)
	f.put(t, 204, f.report(5*time.Minute, 100))
	third := assign()
	f.put(t, 204, f.report(3*time.Minute, 10))
	refresh := func() int32 {
		counter := &waitRefreshCounter{TxStarter: testPool}
		svc := service.NewTaskService(testHandler.Queries, counter, nil, testHandler.TaskService.Bus)
		svc.FeatureFlags, svc.TeamQuota = testHandler.FeatureFlags, testHandler.TeamQuota
		svc.RefreshTeamFallback(t.Context(), []pgtype.UUID{f.binding.RuntimeID})
		return counter.begins.Load()
	}
	check := func(task nativeFallbackTask, waiting bool) {
		t.Helper()
		if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1 AND waiting=$2 AND (quota_wait<>'{}'::jsonb)=$2", task.id, waiting) != 1 {
			t.Fatalf("task %s: want waiting=%t with matching quota hold", task.id, waiting)
		}
		assertWaitNotices(t, task.id, testUserID, 1)
	}
	if n := refresh(); n != 2 {
		t.Fatalf("expected one unchanged wait and one recovery transaction, got %d", n)
	}
	check(first, true)
	check(second, true)
	check(third, false)

	// Never reuse the earlier negative decision across scans, or copy a
	// positive decision to the next waiter without locking its task.
	f.put(t, 204, f.report(time.Second, 10))
	if n := refresh(); n != 2 {
		t.Fatalf("expected a separate transaction for each wake-up, got %d", n)
	}
	for _, task := range []nativeFallbackTask{first, second, third} {
		check(task, false)
	}
}
