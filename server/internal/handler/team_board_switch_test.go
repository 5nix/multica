package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func boardTurnProfile(t *testing.T, runtime, provider string) string {
	t.Helper()
	profile := insertRuntimeProfileFixture(t, t.Context(), "Review "+runtime, provider, "review-first")
	dbfx.Exec(t, "UPDATE agent_runtime SET profile_id=$2 WHERE id=$1", runtime, profile)
	return profile
}

func updateTurnProfile(t *testing.T, profile, field string) {
	t.Helper()
	patch := map[string]any{}
	switch field {
	case "profile command":
		patch["command_name"] = "review-next"
	case "profile args":
		patch["fixed_args"] = []string{"review"}
	case "profile rename":
		patch["display_name"] = "Renamed " + profile
	default:
		t.Fatal(field)
	}
	req := withURLParams(newRequest(http.MethodPatch, "/", patch), "id", testWorkspaceID, "profileId", profile)
	testutil.Call(t, testHandler.UpdateRuntimeProfile, req).Want(http.StatusOK)
}

func TestTeamBoardTurnSwitch(t *testing.T) {
	for _, tc := range []struct {
		name           string
		recoverPrimary bool
		primarySession string
	}{
		{name: "primary completes without session", recoverPrimary: true},
		{name: "primary completes with session", recoverPrimary: true, primarySession: "primary-session"},
		{name: "consecutive backup turns"},
		{name: "profile command"},
		{name: "profile args"},
		{name: "profile rerun"},
		{name: "profile rerun unchanged"},
		{name: "rerun after rejoin"},
		{name: "rerun after checkout change"},
		{name: "rerun selected older attempt"},
		{name: "rerun without snapshot"},
		{name: "profile rename"},
		{name: "same machine different provider", recoverPrimary: true, primarySession: "other-provider"},
		{name: "checkout changed"},
		{name: "membership renewed"},
		{name: "missing checkout snapshot"},
		{name: "native on same node"},
		{name: "native checkout changed"},
		{name: "native membership renewed"},
		{name: "native rerun recovery"},
		{name: "native rerun after rejoin"},
		{name: "native sessionless completion"},
		{name: "explicit fresh turn"},
		{name: "backup completes without session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeFallback(t, true)
			var profile string
			switch tc.name {
			case "profile command", "profile args", "profile rename", "profile rerun", "profile rerun unchanged":
				profile = boardTurnProfile(t, f.backup.RuntimeID, "claude")
			case "same machine different provider":
				dbfx.Exec(t, "UPDATE agent_runtime SET daemon_id=$3 WHERE id IN ($1,$2)", f.primary.RuntimeID, f.backup.RuntimeID, "shared-"+f.agent)
			}
			project := dbfx.Project(t, "Board turns")
			addProjectMemberRow(t, project, testUserID)
			base := linkBoardRepository(t, project)
			issue := createIssueForTest(t, map[string]any{"title": "Review work.txt", "status": "todo", "project_id": project})
			dbfx.Cleanup(t, "DELETE FROM comment WHERE issue_id=$1", issue.ID)
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
			dbfx.Cleanup(t, "DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2", testWorkspaceID, f.agent)

			claim := func(text, runtime, session, dir string) *AgentTaskResponse {
				t.Helper()
				var comment CommentResponse
				postCommentForTest(t, issue.ID, agentMention("Agent", f.agent)+" "+text).Want(http.StatusCreated).JSON(&comment)
				if tc.name == "explicit fresh turn" && text == "Start a new review" {
					dbfx.Exec(t, "UPDATE agent_task_queue SET force_fresh_session=true WHERE trigger_comment_id=$1", comment.ID)
				}
				got := claimProjectWork(t, runtime, true)
				if got == nil || got.RuntimeID != runtime || got.AgentID != f.agent || got.IssueID != issue.ID ||
					got.ProjectID != project || got.TriggerCommentID == nil || *got.TriggerCommentID != comment.ID ||
					got.DispatchedAt == nil || len(got.Repos) != 1 || got.Repos[0].Ref != base {
					t.Fatalf("%s: missing matching project claim for comment %s on runtime %s", text, comment.ID, runtime)
				}
				if got.PriorSessionID != session || got.PriorWorkDir != dir {
					t.Fatalf("%s: prior session and directory = (%q, %q), want (%q, %q)", text, got.PriorSessionID, got.PriorWorkDir, session, dir)
				}
				return got
			}
			complete := func(task *AgentTaskResponse, session, dir string) {
				t.Helper()
				startGenerationTask(t, nativeFallbackTask{id: task.ID, issue: issue.ID}, task.RuntimeID, *task.DispatchedAt)
				body := map[string]string{"runtime_id": task.RuntimeID, "dispatched_at": *task.DispatchedAt, "output": "Reviewed work.txt", "work_dir": dir}
				if session != "" {
					body["session_id"] = session
				}
				req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+task.ID+"/complete", body)
				var done AgentTaskResponse
				testutil.Call(t, testHandler.CompleteTask, withURLParam(req, "taskId", task.ID)).Want(http.StatusOK).JSON(&done)
				if done.Status != "completed" || dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND session_id IS NOT DISTINCT FROM NULLIF($2::text,'') AND work_dir=$3", task.ID, session, dir) != 1 {
					t.Fatalf("task %s did not complete with the reported session and directory", task.ID)
				}
			}

			const backupSession, backupDir = "backup-session", "/tmp/backup-board"
			first := claim("Review the draft", f.backup.RuntimeID, "", "")
			complete(first, backupSession, backupDir)
			switch tc.name {
			case "profile rerun", "profile rerun unchanged", "rerun after rejoin", "rerun selected older attempt", "rerun after checkout change", "rerun without snapshot":
				session, dir := backupSession, backupDir
				switch tc.name {
				case "rerun after rejoin":
					dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, testUserID)
					addProjectMemberRow(t, project, testUserID)
					session, dir = "", ""
				case "rerun after checkout change":
					base = "main"
					dbfx.Exec(t, `UPDATE project_resource SET resource_ref=resource_ref || '{"ref":"main"}'::jsonb WHERE project_id=$1`, project)
					session, dir = "", ""
				case "rerun without snapshot":
					dbfx.Exec(t, "UPDATE agent_task_queue SET issue_snapshot=NULL WHERE id=$1", first.ID)
					session, dir = "", ""
				case "rerun selected older attempt":
					next := claim("Another round", f.backup.RuntimeID, backupSession, backupDir)
					complete(next, "newer-session", "/tmp/newer-work")
				case "profile rerun":
					updateTurnProfile(t, profile, "profile command")
					session, dir = "", ""
				}
				req := withURLParam(newRequest(http.MethodPost, "/api/tasks/"+first.ID+"/rerun", map[string]bool{"fresh": false}), "taskId", first.ID)
				var result AgentTaskResponse
				testutil.Call(t, testHandler.RerunTaskByUser, withChatTestWorkspaceCtx(t, req)).Want(http.StatusAccepted).JSON(&result)
				got := claimProjectWork(t, f.backup.RuntimeID, true)
				if got == nil || got.ID != result.ID || got.PriorSessionID != session || got.PriorWorkDir != dir {
					t.Fatal("wrong project session or directory on explicit rerun")
				}
				return
			}
			if profile != "" {
				updateTurnProfile(t, profile, tc.name)
			}
			if !tc.recoverPrimary {
				switch tc.name {
				case "consecutive backup turns", "profile rename":
					claim("Continue the review", f.backup.RuntimeID, backupSession, backupDir)
					return
				case "native on same node", "native checkout changed", "native membership renewed", "native rerun recovery", "native rerun after rejoin", "native sessionless completion":
					dbfx.Exec(t, "UPDATE team_agent_fallback SET rows=rows-0, version=version+1 WHERE agent_id=$1", f.agent)
					dbfx.Exec(t, "UPDATE agent SET runtime_id=$2,model=$3,thinking_level=$4 WHERE id=$1", f.agent, f.backup.RuntimeID, f.backup.Model, f.backup.ThinkingLevel)
					native := claim("Continue after removing the primary", f.backup.RuntimeID, backupSession, backupDir)
					complete(native, backupSession, backupDir)
					if dbfx.Count(t, "SELECT count(*) FROM team_task_fallback WHERE task_id=$1", native.ID) != 0 {
						t.Fatal("expected a native continuation")
					}
					session, dir := "", ""
					switch tc.name {
					case "native on same node", "native rerun recovery":
						session, dir = backupSession, backupDir
					case "native checkout changed":
						base = "main"
						dbfx.Exec(t, `UPDATE project_resource SET resource_ref=resource_ref || '{"ref":"main"}'::jsonb WHERE project_id=$1`, project)
					case "native membership renewed", "native rerun after rejoin":
						dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, testUserID)
						addProjectMemberRow(t, project, testUserID)
					case "native sessionless completion":
						another := claim("Finish without a session", f.backup.RuntimeID, backupSession, backupDir)
						complete(another, "", backupDir)
					}
					if tc.name == "native rerun recovery" || tc.name == "native rerun after rejoin" {
						req := withURLParam(newRequest(http.MethodPost, "/api/tasks/"+native.ID+"/rerun", map[string]bool{"fresh": false}), "taskId", native.ID)
						var result AgentTaskResponse
						testutil.Call(t, testHandler.RerunTaskByUser, withChatTestWorkspaceCtx(t, req)).Want(http.StatusAccepted).JSON(&result)
						got := claimProjectWork(t, f.backup.RuntimeID, true)
						if got == nil || got.ID != result.ID || got.PriorSessionID != session || got.PriorWorkDir != dir {
							t.Fatal("wrong inherited checkout on manual rerun")
						}
						return
					}
					claim("Review after the settings change", f.backup.RuntimeID, session, dir)
					return
				case "checkout changed":
					base = "main"
					dbfx.Exec(t, `UPDATE project_resource SET resource_ref=resource_ref || '{"ref":"main"}'::jsonb WHERE project_id=$1`, project)
				case "membership renewed":
					dbfx.Exec(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", project, testUserID)
					addProjectMemberRow(t, project, testUserID)
				case "missing checkout snapshot":
					dbfx.Exec(t, "UPDATE agent_task_queue SET issue_snapshot=NULL WHERE id=$1", first.ID)
				case "backup completes without session":
					next := claim("Review again", f.backup.RuntimeID, backupSession, backupDir)
					complete(next, "", backupDir)
				}
				claim("Start a new review", f.backup.RuntimeID, "", "")
				return
			}
			f.recoverPrimary(t)
			second := claim("Check the revised draft", f.primary.RuntimeID, "", "")
			complete(second, tc.primarySession, "/tmp/primary-board")
			dbfx.Exec(t, "UPDATE agent_runtime SET status='offline', last_seen_at=now()-interval '1 hour' WHERE id=$1", f.primary.RuntimeID)
			claim("Review the final draft", f.backup.RuntimeID, "", "")
		})
	}
}
