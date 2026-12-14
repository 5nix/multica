package handler

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Keep one issuer for both dispatches so a different signing key cannot mask a
// missing task binding on a replayed permit.
func templateCapacityController(t *testing.T, f fallbackChatFixture) func(nativeFallbackTask) (teammanaged.Claim, *teammanaged.Permit) {
	t.Helper()
	h := testHandler
	daemon := batchClaimTestDaemonID
	dbfx.Exec(t, "UPDATE agent_runtime SET daemon_id=$2, visibility='public' WHERE id=$1", f.primary.RuntimeID, daemon)
	oldFiles, oldHosts, oldRuns := h.TeamFiles, h.TeamManaged, h.personalRuns
	if err := h.OpenTeamFiles(filepath.Join(t.TempDir(), "files")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.TeamFiles.Close(); h.TeamFiles, h.TeamManaged, h.personalRuns = oldFiles, oldHosts, oldRuns })
	h.personalRuns = nil
	hosts, err := teammanaged.Parse(testUserID + ":" + daemon)
	if err != nil {
		t.Fatal(err)
	}
	h.TeamManaged = hosts
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dispatched := map[teammanaged.Claim]bool{}
	identity, err := teammanaged.NewIdentity("fixture", func(c teammanaged.Claim) (ed25519.PublicKey, bool) { return pub, dispatched[c] }, func(c teammanaged.Claim) bool { return dispatched[c] })
	if err != nil {
		t.Fatal(err)
	}
	if err = h.ConfigurePersonalRuns(identity); err != nil {
		t.Fatal(err)
	}
	return func(task nativeFallbackTask) (teammanaged.Claim, *teammanaged.Permit) {
		t.Helper()
		running, err := h.TaskService.StartTask(t.Context(), parseUUID(task.id))
		if err != nil {
			t.Fatal(err)
		}
		c := teammanaged.Claim{Workspace: testWorkspaceID, Task: task.id, Owner: testUserID, Runtime: f.primary.RuntimeID, Provider: "codex", Daemon: daemon, Generation: uint64(running.DispatchedAt.Time.UnixMicro())}
		dispatched[c] = true
		nonce, err := identity.Challenge(c)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := teammanaged.SignChallenge(key, "fixture", c, nonce)
		if err != nil {
			t.Fatal(err)
		}
		p, err := identity.Verify(c, nonce, sig)
		if err != nil {
			t.Fatal(err)
		}
		return c, p
	}
}

func assertTemplateCapacityPrivacy(t *testing.T, owner, other fallbackChatFixture, task nativeFallbackTask, output string) {
	t.Helper()
	dbfx.Insert(t, "task_message", testutil.Cols{"task_id": task.id, "seq": 1, "type": "text", "content": output})
	request := func(actor fallbackChatFixture, path string) *http.Request {
		user := uuidToString(actor.member.UserID)
		req := newRequestAs(user, http.MethodGet, path, nil)
		addFileTaskSession(t, req, user)
		return req.WithContext(middleware.SetMemberContext(req.Context(), testWorkspaceID, actor.member))
	}
	for _, actor := range []fallbackChatFixture{owner, other} {
		session := withURLParam(request(actor, "/api/chat-sessions/"+owner.session), "sessionId", owner.session)
		transcript := withURLParam(request(actor, "/api/tasks/"+task.id+"/messages"), "taskId", task.id)
		if actor.member.UserID != owner.member.UserID {
			testutil.Call(t, testHandler.GetChatSession, session).Want(http.StatusForbidden)
			testutil.Call(t, testHandler.ListTaskMessagesByUser, transcript).Want(http.StatusNotFound)
			continue
		}
		testutil.Call(t, testHandler.GetChatSession, session).Want(http.StatusOK)
		var messages []protocol.TaskMessagePayload
		testutil.Call(t, testHandler.ListTaskMessagesByUser, transcript).Want(http.StatusOK).JSON(&messages)
		if len(messages) != 1 || messages[0].Content != output {
			t.Fatal("owner did not receive the private task output")
		}
	}
}

func TestTeamTemplateSharedSourceCapacity(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cancel, batch bool
	}{
		{"complete then batch claim", false, true},
		{"cancel then single claim", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, h := t.Context(), testHandler
			a := newFallbackChat(t, false)
			a.recoverPrimary(t)
			dbfx.Exec(t, "UPDATE agent SET max_concurrent_tasks=1 WHERE id=$1", a.agent)
			dbfx.Exec(t, "UPDATE chat_session SET session_id=NULL, work_dir=NULL WHERE id=$1", a.session)
			dbfx.Cleanup(t, "DELETE FROM chat_draft_restore WHERE chat_session_id=$1", a.session)
			b := fallbackChatFixture{nativeFallbackFixture: a.nativeFallbackFixture}
			user, _ := createEphemeralMember(t, testWorkspaceID, "second-reader", "member")
			var err error
			b.member, err = h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: parseUUID(testWorkspaceID), UserID: parseUUID(user)})
			if err != nil {
				t.Fatal(err)
			}
			b.session = dbfx.ChatSession(t, b.agent, testutil.Cols{"creator_id": user, "runtime_id": b.primary.RuntimeID, "explicitly_created_at": testutil.Raw("now()")})
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE chat_session_id=$1", b.session)
			dbfx.Cleanup(t, "DELETE FROM chat_message WHERE chat_session_id=$1", b.session)
			start := templateCapacityController(t, a)
			enableTemplateReview(t, a)
			approveTemplate(t, a)
			const firstInput = "first private question"
			const secondInput = "second private question"
			first := a.send(t, firstInput, a.primary)
			a.claim(t, first, a.primary, !tc.batch, firstInput)
			c1, p1 := start(first)
			r1, err := h.OpenReviewedPersonalRun(ctx, c1, p1, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer r1.Close()
			s1, err := r1.ReviewedTemplate(ctx)
			if err != nil || s1.Owner != uuidToString(a.member.UserID) || s1.Source != a.agent || s1.Instance == "" {
				t.Fatal(s1, err)
			}
			second := b.send(t, secondInput, b.primary)
			if got, _ := claimTaskByRuntimeForTest(t, b.primary.RuntimeID); got != nil {
				t.Fatalf("single claim exceeded source capacity: %s", got.ID)
			}
			batch := decodeBatchClaim(t, postBatchClaim(t, testWorkspaceID, []string{b.primary.RuntimeID}, 2))
			if len(batch.Tasks) != 0 {
				t.Fatal("batch claim exceeded source capacity")
			}
			queued, err := h.Queries.GetAgentTask(ctx, parseUUID(second.id))
			if err != nil || queued.Status != "queued" || queued.AgentID != parseUUID(a.agent) || queued.DispatchedAt.Valid || dbfx.Count(t, "SELECT count(*) FROM task_token WHERE task_id=$1", second.id) != 0 {
				t.Fatalf("second task did not remain queued without a token: status=%s err=%v", queued.Status, err)
			}
			assertTemplateCapacityPrivacy(t, a, b, first, "first private output")
			if tc.cancel {
				_, err = h.TaskService.CancelTask(ctx, parseUUID(first.id))
			} else {
				_, err = h.TaskService.CompleteTask(ctx, parseUUID(first.id), completeResult(t, "first private reply"), "first-session", "/tmp/first-private", "", false, "", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			got := b.claim(t, second, b.primary, tc.batch, secondInput)
			if got.PriorSessionID != "" || got.PriorWorkDir != "" || strings.Contains(got.ChatMessage, firstInput) || strings.Contains(got.ChatMessage, "first private reply") {
				t.Fatal("second dispatch inherited first member's context")
			}
			c2, p2 := start(second)
			if !p1.Valid(c1) {
				t.Fatal("first permit expired before replay check")
			}
			if _, err = h.OpenReviewedPersonalRun(ctx, c2, p1, 1); err == nil {
				t.Fatal("first permit opened second task")
			}
			r2, err := h.OpenReviewedPersonalRun(ctx, c2, p2, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer r2.Close()
			s2, err := r2.ReviewedTemplate(ctx)
			if err != nil || s2.Owner != user || s2.Source != s1.Source || s2.Instance == "" || s2.Instance == s1.Instance {
				t.Fatal(s2, err)
			}
			assertTemplateCapacityPrivacy(t, b, a, second, "second private output")
			fileCtx := context.WithValue(ctx, teamFileUserKey{}, user)
			file, err := h.TeamFiles.Upload(fileCtx, testWorkspaceID, teamfiles.Scope{Kind: teamfiles.Personal}, "second.txt", []byte("second private file"))
			if err != nil {
				t.Fatal(err)
			}
			call := func(actor string, body any) *testutil.Response {
				req := withURLParam(teamRepoRequestAs(t, actor, "", "", body), "fileId", file.ID)
				chi.RouteContext(req.Context()).URLParams.Add("taskId", second.id)
				return testutil.Call(t, h.TeamFileTasks, req)
			}
			call(s1.Owner, nil).Want(http.StatusNotFound)
			var tasks struct{ Tasks []fileTaskOption }
			call(user, nil).Want(http.StatusOK).JSON(&tasks)
			if len(tasks.Tasks) != 1 || tasks.Tasks[0].ID != second.id {
				t.Fatal("second file offered to wrong task")
			}
			call(user, map[string]any{"expected_user_id": user, "selected": true, "version": tasks.Tasks[0].Version}).Want(http.StatusNoContent)
			if data, e := r2.ReadFile(ctx, file.ID); e != nil || string(data) != "second private file" {
				t.Fatal("second member could not read selected file", e)
			}
			if data, e := r1.ReadFile(ctx, file.ID); e == nil || len(data) != 0 {
				t.Fatal("first handle read second member's file")
			}
			if r1.CheckAccess(ctx) == nil {
				t.Fatal("finished task retained personal access")
			}
			templateAPI(t, b, testUserID, map[string]any{"approved": false, "expected_user_id": testUserID, "version": 1}, http.StatusNoContent)
			if data, e := r2.ReadFile(ctx, file.ID); e == nil || len(data) != 0 {
				t.Fatal("withdrawn template retained file access")
			}
			r2.Close()
			if _, err = h.OpenReviewedPersonalRun(ctx, c2, p2, 1); err == nil {
				t.Fatal("withdrawn approval reopened the second task")
			}
		})
	}
}
