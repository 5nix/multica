package handler

import (
	"strings"
	"testing"
)

func TestTeamFallbackChatExitNativeClaim(t *testing.T) {
	for _, exit := range []string{"single row", "single row after attaching project"} {
		for _, turn := range []string{"session and directory", "directory only", "cancelled before start"} {
			t.Run(exit+"/"+turn, func(t *testing.T) {
				f := newFallbackChat(t, true)
				complete := func(task nativeFallbackTask, reply, session, dir string) {
					t.Helper()
					id := parseUUID(task.id)
					if _, err := testHandler.TaskService.StartTask(t.Context(), id); err != nil {
						t.Fatal(err)
					}
					if _, err := testHandler.TaskService.CompleteTask(t.Context(), id, completeResult(t, reply), session, dir, "", false, "", ""); err != nil {
						t.Fatal(err)
					}
				}

				// Establish real primary history so a lookup that skips a sessionless
				// backup turn can also resurrect a stale session from the task table.
				f.recoverPrimary(t)
				first := f.send(t, "primary question", f.primary)
				f.claim(t, first, f.primary, false, "primary question")
				complete(first, "primary answer", "completed-primary", "/tmp/completed-primary")

				dbfx.Exec(t, "UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
				second := f.send(t, "backup question", f.backup)
				f.claim(t, second, f.backup, true, "backup question")
				const backupDir = "/tmp/backup-chat"
				var wantSession, wantDir string
				switch turn {
				case "session and directory":
					complete(second, "backup answer", "backup-session", backupDir)
				case "directory only":
					complete(second, "backup answer", "", backupDir)
				case "cancelled before start":
					dbfx.Cleanup(t, "DELETE FROM chat_draft_restore WHERE chat_session_id=$1", f.session)
					if _, err := testHandler.TaskService.CancelTask(t.Context(), parseUUID(second.id)); err != nil {
						t.Fatal(err)
					}
					assertFallbackChatRoute(t, f.session, second.id, f.backup.RuntimeID, "cancelled", false)
					wantSession, wantDir = "completed-primary", "/tmp/completed-primary"
				}

				var projectID string
				if exit == "single row after attaching project" {
					// A cancelled backup preserves the previous session only within its original scope.
					wantSession, wantDir = "", ""
					projectID = createChatProjectTestProject(t, testWorkspaceID, "Chat exit", "")
					dbfx.Exec(t, "UPDATE chat_session SET project_id=$2 WHERE id=$1", f.session, projectID)
				}
				dbfx.Exec(t, "UPDATE team_agent_fallback SET rows=rows-1, version=version+1 WHERE agent_id=$1", f.agent)
				f.recoverPrimary(t)
				next := f.send(t, "native question", f.primary)
				if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1", next.id) != 0 {
					t.Fatal("next turn unexpectedly enrolled in fallback")
				}
				got := f.deliver(t, next, f.primary, exit == "single row after attaching project")
				if got.ChatSessionID != f.session || got.ProjectID != projectID {
					t.Fatalf("native claim chat=%q project=%q, want %q %q", got.ChatSessionID, got.ProjectID, f.session, projectID)
				}
				if got.PriorSessionID != wantSession || got.PriorWorkDir != wantDir {
					t.Fatalf("native resume session=%q workdir=%q, want %q %q", got.PriorSessionID, got.PriorWorkDir, wantSession, wantDir)
				}
				for _, dir := range []string{got.WorkDir, got.RelativeWorkDir, got.DurableWorkDir, got.RelativeDurableWorkDir} {
					if strings.Contains(dir, "backup-chat") {
						t.Fatalf("native claim inherited backup directory %q", dir)
					}
				}
			})
		}
	}
}
