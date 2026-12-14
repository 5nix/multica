package handler

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type personalFixture struct {
	chat     fallbackChatFixture
	claim    teammanaged.Claim
	id       *teammanaged.Identity
	prove    teammanaged.Prover
	permit   func() *teammanaged.Permit
	isolated atomic.Bool
}

func newPersonalFixture(t *testing.T) *personalFixture {
	t.Helper()
	return personalChatFixture(t, false)
}

func personalChatFixture(t *testing.T, shared bool) *personalFixture {
	t.Helper()
	f := newFallbackChat(t, false)
	f.recoverPrimary(t)
	h := testHandler
	oldFiles, oldHosts, oldRuns := h.TeamFiles, h.TeamManaged, h.personalRuns
	h.personalRuns = nil
	if err := h.OpenTeamFiles(filepath.Join(t.TempDir(), "files")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.TeamFiles.Close(); h.TeamFiles, h.TeamManaged, h.personalRuns = oldFiles, oldHosts, oldRuns })
	withFeatureFlag(t, h, featureflags.TeamFiles, true)
	ctx := t.Context()
	var err error
	if !shared {
		f.member, err = h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: parseUUID(testWorkspaceID), UserID: parseUUID(testUserID)})
		if err != nil {
			t.Fatal(err)
		}
		dbfx.Exec(t, "UPDATE chat_session SET creator_id=$2,session_id=NULL,work_dir=NULL WHERE id=$1", f.session, testUserID)
	} else {
		dbfx.Exec(t, "UPDATE chat_session SET session_id=NULL,work_dir=NULL WHERE id=$1", f.session)
	}
	daemon := "isolated-" + f.primary.RuntimeID
	dbfx.Exec(t, "UPDATE agent_runtime SET daemon_id=$2 WHERE id=$1", f.primary.RuntimeID, daemon)
	h.TeamManaged, err = teammanaged.Parse(testUserID + ":" + daemon)
	if err != nil {
		t.Fatal(err)
	}
	if shared {
		dbfx.Exec(t, "UPDATE agent_runtime SET visibility='public' WHERE id=$1", f.primary.RuntimeID)
		enableTemplateReview(t, f)
		approveTemplate(t, f)
	}
	task := f.send(t, "read selected input", f.primary)
	f.claim(t, task, f.primary, false, "read selected input")
	running, err := h.TaskService.StartTask(ctx, parseUUID(task.id))
	if err != nil {
		t.Fatal(err)
	}
	c := teammanaged.Claim{Workspace: testWorkspaceID, Task: task.id, Owner: testUserID, Runtime: f.primary.RuntimeID, Provider: "codex", Daemon: daemon, Generation: uint64(running.DispatchedAt.Time.UnixMicro())}
	x := &personalFixture{chat: f, claim: c}
	pub, secret, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	x.isolated.Store(true)
	x.id, err = teammanaged.NewIdentity("fixture", func(v teammanaged.Claim) (ed25519.PublicKey, bool) { return pub, v == c }, func(v teammanaged.Claim) bool { return v == c && x.isolated.Load() })
	if err != nil {
		t.Fatal(err)
	}
	x.prove = func(ctx context.Context, claim teammanaged.Claim, nonce [32]byte) ([]byte, error) {
		if ctx.Err() != nil || claim != c {
			return nil, teamfiles.ErrDenied
		}
		return teammanaged.SignChallenge(secret, "fixture", c, nonce)
	}
	x.permit = func() *teammanaged.Permit {
		t.Helper()
		n, err := x.id.Challenge(c)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := teammanaged.SignChallenge(secret, "fixture", c, n)
		if err != nil {
			t.Fatal(err)
		}
		p, err := x.id.Verify(c, n, sig)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, err := h.OpenPersonalRun(ctx, c, x.permit()); err == nil {
		t.Fatal("accepted unknown issuer")
	}
	if err := h.ConfigurePersonalRuns(x.id); err != nil {
		t.Fatal(err)
	}
	return x
}

func TestTeamPersonalFiles(t *testing.T) {
	x := newPersonalFixture(t)
	h := testHandler
	ctx := context.WithValue(t.Context(), teamFileUserKey{}, testUserID)
	file, err := h.TeamFiles.Upload(ctx, testWorkspaceID, teamfiles.Scope{Kind: teamfiles.Personal}, "document.txt", []byte("local contents"))
	if err != nil {
		t.Fatal(err)
	}
	other, _ := createEphemeralMember(t, testWorkspaceID, "other-reader", "member")
	call := func(user string, body any, actor bool) *testutil.Response {
		t.Helper()
		method := http.MethodGet
		if body != nil {
			method = http.MethodPut
		}
		req := newRequestAs(user, method, "/api/team/v1/files/"+file.ID+"/tasks", body)
		addFileTaskSession(t, req, user)
		req = withURLParam(req, "fileId", file.ID)
		if actor {
			req.Header.Set("X-Actor-Source", "task")
		}
		if body != nil {
			chi.RouteContext(req.Context()).URLParams.Add("taskId", x.claim.Task)
		}
		return testutil.Call(t, h.TeamFileTasks, req)
	}
	list := func(n int, selected bool) string {
		t.Helper()
		var resp struct {
			Tasks []fileTaskOption `json:"tasks"`
		}
		call(testUserID, nil, false).Want(200).JSON(&resp)
		if resp.Tasks == nil || len(resp.Tasks) != n {
			t.Fatalf("listed %d tasks, want %d", len(resp.Tasks), n)
		}
		if n == 0 {
			return ""
		}
		row := resp.Tasks[0]
		if row.Selected != selected || row.ID != x.claim.Task || row.AgentName == "" || row.Version == "" {
			t.Fatal("wrong selection")
		}
		return row.Version
	}
	change := func(ver string, selected bool) map[string]any {
		return map[string]any{"expected_user_id": testUserID, "selected": selected, "version": ver}
	}
	list(0, false)
	call(other, nil, false).Want(404)
	call(testUserID, nil, true).Want(403)
	p := x.permit()
	run, err := h.OpenPersonalRun(ctx, x.claim, p)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	if _, err = h.OpenPersonalRun(ctx, x.claim, p); err == nil {
		t.Fatal("duplicate handle")
	}
	deny := func() {
		t.Helper()
		if b, e := run.ReadFile(ctx, file.ID); !errors.Is(e, teamfiles.ErrDenied) || len(b) != 0 {
			t.Fatalf("unexpected access: %v", e)
		}
	}
	deny()
	v := list(1, false)
	body := change(v, true)
	body["expected_user_id"] = other
	call(testUserID, body, false).Want(409)
	call(testUserID, change(v, true), false).Want(204)
	call(testUserID, change(v, true), false).Want(409)
	if err = run.Renew(x.permit()); err != nil {
		t.Fatal(err)
	}
	if b, e := run.ReadFile(ctx, file.ID); e != nil || string(b) != "local contents" {
		t.Fatalf("read selected input: %v", e)
	}
	call(testUserID, change(list(1, true), false), false).Want(204)
	deny()
	call(testUserID, change(v, true), false).Want(409)
	call(testUserID, change(list(1, false), true), false).Want(204)
	v = list(1, true)
	if _, err = h.TeamFiles.Move(ctx, testWorkspaceID, file.ID, teamfiles.Scope{Kind: teamfiles.Public}); err != nil {
		t.Fatal(err)
	}
	deny()
	call(testUserID, change(v, true), false).Want(409)
	call(testUserID, change(list(1, false), true), false).Want(204)
	x.isolated.Store(false)
	deny()
	list(0, false)
	x.isolated.Store(true)
	deny()
	if run.Renew(x.permit()) == nil {
		t.Fatal("revived an expired grant")
	}
	run.Close()
	list(0, false)
}

func TestTeamPersonalGrantBoundary(t *testing.T) {
	x := newPersonalFixture(t)
	h := testHandler
	ctx := t.Context()
	c := x.claim
	openDenied := func() {
		t.Helper()
		if r, err := h.OpenPersonalRun(ctx, c, x.permit()); err == nil || r != nil {
			t.Fatal("unexpected authority")
		}
	}
	reg := h.TeamManaged
	h.TeamManaged = nil
	openDenied()
	h.TeamManaged = reg
	dbfx.Exec(t, "UPDATE agent_task_queue SET dispatched_at=dispatched_at+interval '1 second' WHERE id=$1", c.Task)
	openDenied()
	dbfx.Exec(t, "UPDATE agent_task_queue SET dispatched_at=dispatched_at-interval '1 second' WHERE id=$1", c.Task)
	run, err := h.OpenPersonalRun(ctx, c, x.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	project := createChatProjectTestProject(t, testWorkspaceID, "bound project", "")
	dbfx.Exec(t, "UPDATE chat_session SET project_id=$2 WHERE id=$1", x.chat.session, project)
	if _, err = run.validate(ctx); err == nil {
		t.Fatal("personal task became a project turn")
	}
	dbfx.Exec(t, "UPDATE chat_session SET project_id=NULL WHERE id=$1", x.chat.session)
	if _, err = run.validate(ctx); err == nil {
		t.Fatal("revived a compromised context")
	}
	run.Close()
	dbfx.Exec(t, "UPDATE chat_session SET project_id=$2 WHERE id=$1", x.chat.session, project)
	openDenied()
}

// Low-level tests drive permit rotation and withdrawal one step at a time.
// Only ControlPersonalRun should open a resource handle outside tests.
func (h *Handler) OpenPersonalRun(ctx context.Context, c teammanaged.Claim, p *teammanaged.Permit) (*PersonalRun, error) {
	return h.openPersonalRun(ctx, c, p, 0)
}

func (h *Handler) openPersonalRun(ctx context.Context, c teammanaged.Claim, p *teammanaged.Permit, reviewVersion int64) (*PersonalRun, error) {
	return h.openPersonalSession(ctx, c, p, reviewVersion, personalAuthority{})
}

// OpenReviewedPersonalRun keeps the native source task and its concurrency slot.
// It never grants the author access to the requester's resources.
func (h *Handler) OpenReviewedPersonalRun(ctx context.Context, c teammanaged.Claim, p *teammanaged.Permit, version int64) (*PersonalRun, error) {
	if version <= 0 {
		return nil, teamfiles.ErrDenied
	}
	return h.openPersonalRun(ctx, c, p, version)
}
