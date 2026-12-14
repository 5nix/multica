package handler

import (
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestTeamFallbackChatResumeDelivery(t *testing.T) {
	for _, tc := range []struct {
		name                                                 string
		sameNode, sessionless, fresh, resume, foreignPointer bool
	}{
		{name: "cross-node"},
		{name: "foreign-pointer-with-older-local-task", sameNode: true, foreignPointer: true},
		{name: "return-after-sessionless-turn", sessionless: true},
		{name: "same-node", sameNode: true, resume: true},
		{name: "forced-fresh", sameNode: true, fresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeFallback(t, true)
			f.recoverPrimary(t)
			// A complete but stale primary pointer must not hide a later turn.
			chat := dbfx.ChatSession(t, f.agent, testutil.Cols{
				"runtime_id": f.primary.RuntimeID, "session_id": "old-session", "work_dir": "/old",
			})
			if tc.foreignPointer {
				dbfx.Exec(t, `UPDATE chat_session SET runtime_id=$2,session_id='foreign-session',work_dir='/foreign' WHERE id=$1`, chat, f.backup.RuntimeID)
			}
			now := time.Now().UTC()
			dbfx.Task(t, f.agent, testutil.Cols{
				"chat_session_id": chat, "runtime_id": f.primary.RuntimeID, "status": "completed",
				"completed_at": now.Add(-4 * time.Minute), "session_id": "old-session", "work_dir": "/old",
			})
			lastRuntime := f.backup.RuntimeID
			if tc.sameNode {
				lastRuntime = f.primary.RuntimeID
			}
			last := testutil.Cols{
				"chat_session_id": chat, "runtime_id": lastRuntime, "status": "completed",
				"completed_at": now.Add(-time.Minute), "session_id": "latest-session", "work_dir": "/latest",
			}
			if tc.sessionless {
				delete(last, "session_id")
			}
			prior := dbfx.Task(t, f.agent, last)
			message := func(owner, role, content string, offset time.Duration) {
				t.Helper()
				dbfx.Insert(t, "chat_message", testutil.Cols{"chat_session_id": chat, "task_id": owner,
					"role": role, "content": content, "created_at": now.Add(offset)})
			}
			message(prior, "user", "previous question", -3*time.Minute)
			message(prior, "assistant", "previous answer Bearer private-example", -2*time.Minute)
			id := dbfx.Task(t, f.agent, testutil.Cols{
				"chat_session_id": chat, "runtime_id": f.primary.RuntimeID, "force_fresh_session": tc.fresh, "initiator_user_id": testUserID,
				"context":  testutil.Raw(`'{"team_fallback":true,"chat_input_actor_type":"member"}'::jsonb`),
				"work_dir": "/copied", "durable_work_dir": "/copied-durable",
			})
			dbfx.Exec(t, `UPDATE agent_task_queue SET chat_input_task_id=id WHERE id=$1`, id)
			dbfx.Exec(t, `INSERT INTO team_task_fallback
				(task_id,workspace_id,agent_id,owner_id,root_task_id,version,candidates,row_index,retries,waiting,reason)
				SELECT $1,c.workspace_id,a.id,a.owner_id,$1,c.version,
					jsonb_agg(node.value || jsonb_build_object('runtime_owner',r.owner_id,'provider',r.provider) ORDER BY node.ord),
					0,0,false,'initial'
				FROM team_agent_fallback c JOIN agent a ON a.id=c.agent_id
				CROSS JOIN LATERAL jsonb_array_elements(c.rows) WITH ORDINALITY node(value,ord)
				JOIN agent_runtime r ON r.id=(node.value->>'runtime_id')::uuid
				WHERE a.id=$2 GROUP BY c.workspace_id,a.id,a.owner_id,c.version`, id, f.agent)
			dbfx.Cleanup(t, `DELETE FROM task_token WHERE workspace_id=$1 AND agent_id=$2`, testWorkspaceID, f.agent)
			message(id, "user", "current input", 0)
			next := dbfx.Task(t, f.agent, testutil.Cols{"chat_session_id": chat, "runtime_id": f.primary.RuntimeID, "priority": -1})
			message(next, "user", "queued follow-up", time.Minute)
			got := f.deliver(t, nativeFallbackTask{id: id}, f.primary, false)
			if got.ChatSessionID != chat || got.ChatSkillMessage == nil || *got.ChatSkillMessage != "current input" ||
				got.ThreadName != "current input" || got.ChatResumeMessage != nil {
				t.Fatal("history changed the current input, skill source or chat identity")
			}
			if got.WorkDir != "" || got.RelativeWorkDir != "" || got.DurableWorkDir != "" || got.RelativeDurableWorkDir != "" {
				t.Fatal("unverified queue directory delivered")
			}
			if tc.resume {
				if got.PriorSessionID != "latest-session" || got.PriorWorkDir != "/latest" || got.ChatMessage != "current input" {
					t.Fatal("latest same-runtime session was not resumed natively")
				}
				return
			}
			if got.PriorSessionID != "" || got.PriorWorkDir != "" {
				t.Fatal("stale or foreign session or directory delivered")
			}
			q, a := strings.Index(got.ChatMessage, "previous question"), strings.Index(got.ChatMessage, "previous answer")
			if q < 0 || a <= q || !strings.HasSuffix(got.ChatMessage, "current input") || strings.Count(got.ChatMessage, "current input") != 1 ||
				strings.Contains(got.ChatMessage, "queued follow-up") || strings.Contains(got.ChatMessage, "private-example") {
				t.Fatal("cold input must include ordered, redacted history and only the current turn")
			}
		})
	}
}

func TestTeamFallbackChatResumePointerOnly(t *testing.T) {
	f := newNativeFallback(t, true)
	id := dbfx.ChatSession(t, f.agent, testutil.Cols{"runtime_id": f.primary.RuntimeID, "session_id": "local", "work_dir": "/local"})
	cs, err := testHandler.Queries.GetChatSession(t.Context(), parseUUID(id))
	if err != nil {
		t.Fatal(err)
	}
	task := db.AgentTaskQueue{RuntimeID: cs.RuntimeID, AgentID: cs.AgentID, ChatSessionID: cs.ID}
	prior, _, err := testHandler.currentFallbackChatSession(t.Context(), cs, task, db.GetLastChatTaskSessionRow{}, "")
	if err != nil || prior.SessionID.String != "local" || prior.WorkDir.String != "/local" {
		t.Fatalf("same-node pointer lost: %v", err)
	}
	dbfx.Task(t, f.agent, testutil.Cols{"chat_session_id": id, "runtime_id": f.backup.RuntimeID, "status": "failed", "started_at": time.Now().Add(-time.Minute), "completed_at": time.Now()})
	prior, _, err = testHandler.currentFallbackChatSession(t.Context(), cs, task, db.GetLastChatTaskSessionRow{}, "")
	if err != nil || prior.SessionID.Valid || prior.WorkDir.Valid {
		t.Fatalf("unexpected resume after sessionless turn: %v", err)
	}
}
