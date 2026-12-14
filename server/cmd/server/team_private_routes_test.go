package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
)

func (f *privateRouteFixture) fallbackRun() string {
	return f.once("fallback", func() string {
		s := f.shared
		task := f.fx.Task(f.t, s.agentID, dbfx.Cols{
			"issue_id": f.issue(), "runtime_id": s.runtimeID, "status": "failed", "context": `{"team_fallback":true}`,
			"originator_user_id": s.insiderID, "accountable_user_id": s.insiderID,
		})
		f.fx.InsertNoID(f.t, "team_task_fallback", dbfx.Cols{
			"workspace_id": f.fx.WorkspaceID, "agent_id": s.agentID, "owner_id": s.insiderID, "task_id": task, "root_task_id": task,
			"version": 1, "row_index": 0, "retries": 0, "waiting": false, "reason": "probe",
			"candidates": fmt.Sprintf(`[{"runtime_id":%q,"runtime_owner":%q,"provider":"handler_test_runtime","model":"probe"}]`, s.runtimeID, s.insiderID),
		}, "task_id = $1", task)
		return task
	})
}

func (f *privateRouteFixture) teamFileRequest(token string, req *http.Request, want int, result any) {
	f.t.Helper()
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Workspace-ID", f.fx.WorkspaceID)
	rec := httptest.NewRecorder()
	f.shared.router.ServeHTTP(rec, req)
	if rec.Code != want {
		f.t.Fatalf("%s %s got %d %s, want %d", req.Method, req.URL, rec.Code, rec.Body, want)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), result); err != nil {
		f.t.Fatal(err)
	}
}

func (f *privateRouteFixture) teamFile() string {
	return f.once("teamFile", func() string {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		part, err := w.CreateFormFile("file", "probe.txt")
		if err != nil {
			f.t.Fatal(err)
		}
		if _, err := part.Write([]byte("private probe")); err != nil {
			f.t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			f.t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/team/v1/files?kind=project&project_id="+f.projectID, &buf)
		req.Header.Set("Content-Type", w.FormDataContentType())
		var file teamfiles.File
		f.teamFileRequest(f.shared.insiderToken, req, http.StatusCreated, &file)
		if file.ID == "" || file.Scope.Kind != teamfiles.Project || file.Scope.ProjectID != f.projectID {
			f.t.Fatalf("unexpected uploaded file: %+v", file)
		}
		return file.ID
	})
}

// Both callers own a live run. A missing run would hide a file access
// regression behind the same 404 as an inaccessible file.
func (f *privateRouteFixture) personalTask(caller string) string {
	if task := f.ids["personal:"+caller]; task != "" {
		return task
	}
	t, h := f.t, f.shared.handler
	claims := map[teammanaged.Claim]bool{}
	var hosts string
	for _, user := range []string{f.shared.insiderID, f.shared.outsiderID} {
		daemon := "probe-" + uuid.NewString()
		if hosts != "" {
			hosts += ","
		}
		hosts += user + ":" + daemon
		runtime := f.fx.Runtime(t, "Probe "+user, dbfx.Cols{"owner_id": user, "daemon_id": daemon, "provider": "codex"})
		agent := f.fx.Agent(t, "Probe "+user, runtime, dbfx.Cols{"owner_id": user})
		session := f.fx.ChatSession(t, agent, dbfx.Cols{"creator_id": user})
		task := uuid.NewString()
		now := time.Now().Truncate(time.Microsecond)
		f.fx.Task(t, agent, dbfx.Cols{
			"id": task, "runtime_id": runtime, "status": "running", "started_at": now, "dispatched_at": now,
			"chat_session_id": session, "chat_input_task_id": task, "initiator_user_id": user,
			"originator_user_id": user, "accountable_user_id": user, "originator_source": "direct_human",
			"trigger_evidence_kind": "chat", "trigger_evidence_ref_id": session,
			"context": fmt.Sprintf(`{"interactive_chat_task":%q,"chat_input_actor_type":"member"}`, task),
		})
		f.fx.Insert(t, "chat_message", dbfx.Cols{"chat_session_id": session, "task_id": task, "role": "user", "content": "Probe"})
		claims[teammanaged.Claim{Workspace: f.fx.WorkspaceID, Task: task, Owner: user, Runtime: runtime, Provider: "codex", Daemon: daemon, Generation: uint64(now.UnixMicro())}] = true
		f.ids["personal:"+user] = task
	}
	var err error
	h.TeamManaged, err = teammanaged.Parse(hosts)
	if err != nil {
		t.Fatal(err)
	}
	public, secret, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := teammanaged.NewIdentity("probe", func(c teammanaged.Claim) (ed25519.PublicKey, bool) { return public, claims[c] }, func(c teammanaged.Claim) bool { return claims[c] })
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ConfigurePersonalRuns(identity); err != nil {
		t.Fatal(err)
	}
	prove := func(_ context.Context, claim teammanaged.Claim, challenge [32]byte) ([]byte, error) {
		return teammanaged.SignChallenge(secret, "probe", claim, challenge)
	}
	for c := range claims {
		ctx, cancel := context.WithCancel(t.Context())
		ready := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- h.ControlPersonalRun(ctx, c, 0, prove, func(ctx context.Context, _ *handler.PersonalSession) error {
				close(ready)
				<-ctx.Done()
				return ctx.Err()
			})
		}()
		select {
		case <-ready:
			t.Cleanup(func() { cancel(); <-done })
		case err := <-done:
			cancel()
			t.Fatalf("controller admission failed: %v", err)
		}
	}
	return f.ids["personal:"+caller]
}

func (f *privateRouteFixture) fileSelection(caller string) string {
	token := f.shared.insiderToken
	if caller == f.shared.outsiderID {
		// A former member can still hold the correct selection version.
		token = f.shared.outsiderToken
		f.fx.InsertNoID(f.t, "project_member", dbfx.Cols{"workspace_id": f.fx.WorkspaceID, "project_id": f.projectID, "user_id": caller},
			"project_id=$1 AND user_id=$2", f.projectID, caller)
		defer f.fx.Exec(f.t, "DELETE FROM project_member WHERE workspace_id=$1 AND project_id=$2 AND user_id=$3", f.fx.WorkspaceID, f.projectID, caller)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/team/v1/files/"+f.teamFile()+"/tasks", nil)
	var list struct {
		Tasks []struct{ ID, Version string }
	}
	f.teamFileRequest(token, req, http.StatusOK, &list)
	if len(list.Tasks) != 1 || list.Tasks[0].ID != f.personalTask(caller) || list.Tasks[0].Version == "" {
		f.t.Fatalf("unexpected task options: %+v", list)
	}
	return fmt.Sprintf(`{"expected_user_id":%q,"selected":true,"version":%q}`, caller, list.Tasks[0].Version)
}
