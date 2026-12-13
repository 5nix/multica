package handler

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

func TestTeamPersonalOriginNativeDispatch(t *testing.T) {
	for _, source := range []string{"agent", "approval continuation", "wakeup retry", "quick create"} {
		t.Run(source, func(t *testing.T) {
			f := newFallbackChat(t, false)
			f.recoverPrimary(t)
			ctx, h := t.Context(), testHandler
			session, err := h.Queries.GetChatSession(ctx, parseUUID(f.session))
			if err != nil {
				t.Fatal(err)
			}
			agent, err := h.Queries.GetAgent(ctx, session.AgentID)
			if err != nil {
				t.Fatal(err)
			}
			var id pgtype.UUID
			switch source {
			case "approval continuation":
				sent, err := h.TaskService.SendDirectChatMessage(ctx, session, agent, session.CreatorID, "Resume after approval", nil, "member", session.CreatorID)
				if err != nil {
					t.Fatal(err)
				}
				id = sent.Task.ID
			case "agent":
				sent, err := h.TaskService.SendDirectChatMessage(ctx, session, agent, session.CreatorID, "Follow up", nil, "agent", agent.ID)
				if err != nil {
					t.Fatal(err)
				}
				id = sent.Task.ID
			case "wakeup retry":
				w := seedChatWakeup(t, f.session, f.agent, uuidToString(session.CreatorID))
				dbfx.Exec(t, "UPDATE chat_wakeup SET status='fired',last_task_id=$2 WHERE id=$1", w, dbid.NewV7())
				svc := service.ChatWakeupService{Tasks: h.TaskService}
				fired, err := svc.Retry(ctx, session.ID, parseUUID(w))
				if err != nil {
					t.Fatal(err)
				}
				id = fired.LastTaskID
			case "quick create":
				empty := pgtype.UUID{}
				task, err := h.TaskService.EnqueueQuickCreateTask(ctx, session.WorkspaceID, session.CreatorID, agent.ID, empty, "Draft a task", "medium", "", empty, empty, nil)
				if err != nil {
					t.Fatal(err)
				}
				id = task.ID
				dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE id=$1", id)
			}
			f.deliver(t, nativeFallbackTask{id: uuidToString(id)}, f.primary, false)
			task, err := h.Queries.GetAgentTask(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if task.OriginatorUserID != session.CreatorID || task.OriginatorSource.String != "direct_human" {
				t.Fatal("expected a human-attributed native task")
			}
			if personalChatOrigin(task) {
				t.Fatal("native dispatch granted personal chat authority")
			}
		})
	}
}

func TestTeamPersonalOriginRecheck(t *testing.T) {
	x := newPersonalFixture(t)
	ctx := t.Context()
	run, err := testHandler.OpenPersonalRun(ctx, x.claim, x.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	dbfx.Exec(t, "UPDATE agent_task_queue SET context=jsonb_build_object('chat_input_actor_type','agent') WHERE id=$1", x.claim.Task)
	if err := run.CheckAccess(ctx); !errors.Is(err, teamfiles.ErrDenied) {
		t.Fatalf("changed sender retained access: %v", err)
	}
	dbfx.Exec(t, "UPDATE agent_task_queue SET context=jsonb_build_object('chat_input_actor_type','member') WHERE id=$1", x.claim.Task)
	if err := run.CheckAccess(ctx); !errors.Is(err, teamfiles.ErrDenied) {
		t.Fatalf("restoring sender revived access: %v", err)
	}
}

func TestTeamPersonalInteractiveSubmission(t *testing.T) {
	for _, authenticated := range []bool{false, true} {
		f := newFallbackChat(t, false)
		withFeatureFlag(t, testHandler, featureflags.TeamFiles, true)
		dbfx.Cleanup(t, "DELETE FROM chat_submission_receipt WHERE chat_session_id=$1", f.session)
		body := map[string]string{"submission_id": uuid.NewString(), "content": "interactive origin"}
		var original string
		for _, live := range []bool{authenticated, !authenticated} {
			req := f.messageRequest(body)
			if live {
				addFileTaskSession(t, req, uuidToString(f.member.UserID))
			}
			var sent SendChatMessageResponse
			testutil.Call(t, testHandler.SendChatMessage, req).Want(201).JSON(&sent)
			if original != "" && sent.TaskID != original {
				t.Fatal("replayed submission created a second task")
			}
			original = sent.TaskID
			task, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(original))
			if err != nil || personalChatOrigin(task) != authenticated {
				t.Fatalf("unexpected authority after submission live=%t original=%t err=%v", live, authenticated, err)
			}
		}
	}
}
