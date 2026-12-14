//go:build darwin || linux

package teamexec

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teamrepos"
)

// Only the test scheduler updates the active attempt. The caller models an
// authenticated tool connection, independent of the signed-in file user.
type workflow struct {
	chain          teamfallback.Chain
	active, caller *attempt
	member         teamfiles.Member
	owner          teamrepos.Actor
	scope          teamrepos.Scope
	pushes         int
}

func (w *workflow) claim() (teamrepos.Claim, error) {
	if w.chain.State != "running" || w.active == nil || w.active != w.caller {
		return teamrepos.Claim{}, teamrepos.ErrDenied
	}
	a := w.chain.Attempts[len(w.chain.Attempts)-1]
	r := w.active.issued
	if r.Binding != alice || r.Node.Provider != a.Row.RuntimeID || r.Generation != uint64(a.Generation) {
		return teamrepos.Claim{}, teamrepos.ErrDenied
	}
	return teamrepos.Claim{Workspace: alice.Workspace, Task: alice.Task, Project: "private", Agent: "agent", Runtime: a.Row.RuntimeID, Generation: r.Generation}, nil
}

func (w *workflow) Current(_ context.Context, s teamrepos.Scope) (teamrepos.Actor, error) {
	if s != w.scope || w.member.User != w.owner.User || w.member.Workspace != s.Workspace {
		return teamrepos.Actor{}, teamrepos.ErrDenied
	}
	return w.owner, nil
}

func (w *workflow) Resolve(_ context.Context, c teamrepos.Claim, op teamrepos.Operation) (teamrepos.Binding, error) {
	current, err := w.claim()
	if err != nil || c != current || (op != teamrepos.Read && op != teamrepos.Push) {
		return teamrepos.Binding{}, teamrepos.ErrDenied
	}
	return teamrepos.Binding{Claim: current, Scope: w.scope, Initiator: w.owner, RepositoryID: 7,
		Operation: op, PersonalConsent: w.owner.User == alice.User, RootTaskID: alice.Task, EffectID: "publish"}, nil
}

func (w *workflow) Installation(_ context.Context, p teamrepos.Principal) (teamrepos.Installation, error) {
	return teamrepos.Installation{Scope: w.scope, Active: p.Scope == w.scope && p.User == w.owner.User, All: true}, nil
}

func (w *workflow) Repository(_ context.Context, p teamrepos.Principal, id int64, op teamrepos.Operation) (teamrepos.Repository, error) {
	if p.Scope != w.scope || p.User != w.owner.User || id != 7 || (op != teamrepos.Read && op != teamrepos.Push) {
		return teamrepos.Repository{}, teamrepos.ErrDenied
	}
	return teamrepos.Repository{Scope: w.scope, ID: id, Name: alice.Repository}, nil
}

func (*workflow) Search(context.Context, teamrepos.Principal, string, string) ([]teamrepos.Repository, string, error) {
	return nil, "", teamrepos.ErrDenied
}

func (w *workflow) Write(context.Context, teamrepos.Binding, teamrepos.Operation) error {
	w.pushes++
	return nil
}

type workflowFiles struct{ *workflow }

func (f workflowFiles) Current(_ context.Context, ws string) (teamfiles.Member, error) {
	if ws != f.member.Workspace {
		return teamfiles.Member{}, teamfiles.ErrDenied
	}
	return f.member, nil
}

func (workflowFiles) ProjectAccess(context.Context, teamfiles.Member, string, bool) error {
	return teamfiles.ErrDenied
}

func (f workflowFiles) ResolveTask(_ context.Context, ws, task string, _ bool) (teamfiles.Attempt, error) {
	c, err := f.claim()
	if err != nil || ws != c.Workspace || task != c.Task {
		return teamfiles.Attempt{}, teamfiles.ErrDenied
	}
	n := f.active.issued.Node
	return teamfiles.Attempt{
		Initiator: teamfiles.Member{Workspace: ws, User: f.owner.User}, Task: task, Node: c.Runtime, Generation: c.Generation,
		Synthetic: n.Provider == first.Provider || n.Provider == second.Provider,
		Managed:   f.active.broker.registered[first] == n || f.active.broker.registered[second] == n,
		Audience:  teamfiles.Scope{Kind: teamfiles.Personal},
	}, nil
}

func TestPersonalWorkflow(t *testing.T) {
	for _, mode := range []teamrepos.Change{teamrepos.Select, teamrepos.Enable} {
		t.Run(string(mode), func(t *testing.T) { runPersonalWorkflow(t, mode) })
	}
}

func runPersonalWorkflow(t *testing.T, mode teamrepos.Change) {
	ctx, ws := t.Context(), alice.Workspace
	b := openBroker(t, t.TempDir())
	check(t, b.provision(alice))
	w := &workflow{
		member: teamfiles.Member{Workspace: ws, User: alice.User},
		owner:  teamrepos.Actor{Workspace: ws, User: alice.User, Member: true, Session: "session", GitHubID: 1},
		scope:  teamrepos.Scope{Workspace: ws, Source: teamrepos.Personal, AccountID: 1, InstallationID: 2},
	}
	repos := teamrepos.New(w, w)
	files, err := teamfiles.NewLocal(filepath.Join(t.TempDir(), "files"), workflowFiles{w})
	check(t, err)
	defer files.Close()
	change := func(version uint64, action teamrepos.Change, ids ...int64) {
		t.Helper()
		token, err := repos.Begin(ctx, w.scope, version, action, ids)
		check(t, err)
		check(t, repos.Finish(ctx, w.scope, token, true))
	}
	if mode == teamrepos.Select {
		change(0, mode, 7)
	} else {
		change(0, mode)
	}
	input, err := files.Upload(ctx, ws, teamfiles.Scope{Kind: teamfiles.Personal}, "input", []byte("draft"))
	check(t, err)
	selectInput := func() (teamfiles.Selection, string) {
		t.Helper()
		ref, err := files.Select(ctx, ws, alice.Task, input.ID)
		check(t, err)
		data, err := files.ReadTask(ctx, ref)
		check(t, err)
		if string(data) != "draft" {
			t.Fatal("wrong task input")
		}
		return ref, string(data)
	}
	var live []teamfallback.Candidate
	for _, n := range []*node{first, second} {
		row := teamfallback.Row{RuntimeID: n.Provider}
		w.chain.Rows = append(w.chain.Rows, row)
		live = append(live, teamfallback.Candidate{Row: row, Authorized: b.registered[n] == *n, Online: true})
	}
	launch := func(n *node) teamrepos.Claim {
		t.Helper()
		a := w.chain.Attempts[len(w.chain.Attempts)-1]
		for _, kind := range []string{"claim", "start"} {
			check(t, w.chain.Apply(teamfallback.Event{Kind: kind, Generation: a.Generation, RuntimeID: a.Row.RuntimeID}, live))
		}
		w.active = start(t, b, alice, n, uint64(a.Generation))
		w.caller = w.active
		c, err := w.claim()
		check(t, err)
		check(t, repos.CheckRead(ctx, c, 7))
		return c
	}
	tool := func(c teamrepos.Claim, q request) (string, error) {
		if err := repos.CheckRead(ctx, c, 7); err != nil {
			return "", err
		}
		return w.caller.tool(q)
	}
	wantErr := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	check(t, w.chain.Apply(teamfallback.Event{Kind: "select"}, live))
	old := launch(first)
	ref, draft := selectInput()
	one := w.active
	expect(t, one, request{"install", "sample", ""}, "")
	write := request{"write", "sample", draft + " edited"}
	_, err = tool(old, write)
	check(t, err)
	save := request{"save_handoff", "", sampleSummary}
	read := request{Op: "read_handoff"}
	_, err = tool(old, save)
	check(t, err)
	check(t, repos.Write(ctx, old, 7, teamrepos.Push))

	live[0].Exhausted = true
	check(t, one.transition("lost"))
	w.active = nil
	_, err = b.start(alice, second, 2)
	reject(t, err)
	_, err = files.ReadTask(ctx, ref)
	wantErr(err, teamfiles.ErrDenied)
	check(t, one.transition("ready"))
	_, err = one.tool(write)
	reject(t, err)
	event := teamfallback.Event{Kind: "failure", RuntimeID: old.Runtime, Generation: int(old.Generation),
		Failure: teamfallback.Failure{Code: "provider_quota_limit", Stopped: true, WriterReleased: true}}
	check(t, w.chain.Apply(event, live))
	current := launch(second)
	wantErr(w.chain.Apply(event, live), teamfallback.ErrRejected)
	stale := current
	stale.Generation = old.Generation
	wantErr(repos.CheckRead(ctx, stale, 7), teamrepos.ErrDenied)
	event.RuntimeID = current.Runtime
	wantErr(w.chain.Apply(event, live), teamfallback.ErrRejected)
	wantErr(repos.Write(ctx, old, 7, teamrepos.Push), teamrepos.ErrDenied)
	wantErr(repos.Write(ctx, current, 7, teamrepos.Push), teamrepos.ErrDuplicate)
	_, err = files.ReadTask(ctx, ref)
	wantErr(err, teamfiles.ErrDenied)
	fresh, _ := selectInput()
	w.caller = one
	_, err = files.ReadTask(ctx, fresh)
	wantErr(err, teamfiles.ErrDenied)
	_, err = one.tool(request{"write", "sample", "late"})
	reject(t, err)
	w.caller = w.active
	expect(t, w.active, request{"dependency", "sample", ""}, "synthetic dependency")
	summary, err := tool(current, read)
	check(t, err)
	if summary != sampleSummary {
		t.Fatal("wrong handoff")
	}
	got, err := tool(current, request{"read", "sample", ""})
	check(t, err)
	if got != write.Data {
		t.Fatalf("lost edits: %q", got)
	}
	write.Data = "continued"
	_, err = tool(current, write)
	check(t, err)

	bob := binding{ws, "B", alice.Base, alice.Repository, "task-b"}
	check(t, b.provision(bob))
	w.caller = start(t, b, bob, second, 1)
	missing(t, w.caller, "read", "dependency")
	w.member.User = bob.User
	_, _, err = files.Download(ctx, ws, input.ID)
	wantErr(err, teamfiles.ErrDenied)
	_, err = files.ReadTask(ctx, fresh)
	wantErr(err, teamfiles.ErrDenied)
	wantErr(repos.CheckRead(ctx, current, 7), teamrepos.ErrDenied)
	w.member.User, w.caller = alice.User, w.active
	check(t, repos.CheckRead(ctx, current, 7))
	if mode == teamrepos.Enable {
		change(1, teamrepos.Disable)
	} else {
		change(1, teamrepos.Select)
	}
	wantErr(repos.CheckRead(ctx, current, 7), teamrepos.ErrDenied)
	wantErr(repos.Write(ctx, current, 7, teamrepos.Push), teamrepos.ErrDenied)
	for _, q := range []request{read, save, {"read", "sample", "revoked"}, {"write", "sample", "revoked"}} {
		_, err = tool(current, q)
		wantErr(err, teamrepos.ErrDenied)
	}
	saved, err := b.root.ReadFile(w.active.issued.scope("read") + "/sample")
	check(t, err)
	if string(saved) != write.Data {
		t.Fatalf("unexpected edits after revocation: %q", saved)
	}
	if w.pushes != 1 {
		t.Fatalf("dispatched %d pushes", w.pushes)
	}
	real := &node{"real-provider", second.Subscription}
	b.registered[real] = *real
	check(t, w.active.transition("ready"))
	_, err = b.start(alice, real, 3)
	reject(t, err)
}
