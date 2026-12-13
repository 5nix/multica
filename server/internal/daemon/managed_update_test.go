//go:build teammanaged

package daemon

import (
	"context"
	"log/slog"
	"testing"

	"github.com/multica-ai/multica/server/internal/cli"
)

func TestTeamManagedDaemonRejectsOffers(t *testing.T) {
	recorder, reports := queuedUpdateDaemon(t, nil)
	d := New(Config{WorkspacesRoot: t.TempDir()}, slog.Default())
	d.client, d.runUpdateFn = recorder.client, recorder.runUpdateFn
	d.handleUpdate(context.Background(), "first", &PendingUpdate{ID: "immediate", TargetVersion: "v1.0.0"})
	d.activeTasks.Store(1)
	d.handleUpdate(context.Background(), "second", deferrable("queued"))
	got := statuses(reports())
	if len(got) != 2 || got[0] != "immediate:failed" || got[1] != "queued:failed" {
		t.Fatalf("reports: %v", got)
	}
}

func TestTeamManagedDaemonSkipsReleasePoll(t *testing.T) {
	d := New(Config{WorkspacesRoot: t.TempDir(), CLIVersion: "v1.0.0", AutoUpdateEnabled: true}, slog.Default())
	prev := fetchLatestRelease
	t.Cleanup(func() { fetchLatestRelease = prev })
	fetchLatestRelease = func() (*cli.GitHubRelease, error) {
		t.Fatal("managed build contacted release service")
		return nil, nil
	}
	d.tryAutoUpdate(context.Background())
}
