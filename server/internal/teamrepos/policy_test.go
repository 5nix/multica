package teamrepos

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fixture struct {
	*Service
	actor                   Actor
	install                 Installation
	binding                 Binding
	repos                   map[int64]Repository
	repoErr, writeErr       error
	calls, writes, orgCalls atomic.Int32
	onRead                  func()
}

func setup() *fixture {
	a := Actor{Workspace: "w", User: "a", Session: "s", GitHubID: 1, Member: true}
	scope := Scope{"w", Personal, 1, 10}
	f := &fixture{actor: a, install: Installation{scope, true, false}, repos: map[int64]Repository{},
		binding: Binding{Claim: Claim{Workspace: "w", Task: "task", Project: "project", Agent: "agent", Runtime: "runtime", Generation: 1}, Scope: scope, Initiator: a, RepositoryID: 2, Operation: Read, PersonalConsent: true}}
	f.binding.RootTaskID = f.binding.Task
	f.Service = New(f, f)
	f.add(2)
	f.add(3)
	return f
}
func (f *fixture) add(id int64) {
	f.repos[id] = Repository{Scope: f.install.Scope, ID: id, Name: "sample"}
}
func (f *fixture) Current(context.Context, Scope) (Actor, error)              { return f.actor, nil }
func (f *fixture) Resolve(context.Context, Claim, Operation) (Binding, error) { return f.binding, nil }
func (f *fixture) Installation(_ context.Context, p Principal) (Installation, error) {
	if p.Source == Organization {
		f.orgCalls.Add(1)
	}
	return f.install, nil
}
func (f *fixture) Repository(_ context.Context, p Principal, id int64, _ Operation) (Repository, error) {
	f.calls.Add(1)
	if p.Source == Organization {
		f.orgCalls.Add(1)
	}
	if f.onRead != nil {
		f.onRead()
	}
	if f.repoErr != nil {
		return Repository{}, f.repoErr
	}
	r, ok := f.repos[id]
	if !ok {
		return Repository{}, ErrDenied
	}
	return r, nil
}
func (f *fixture) Search(_ context.Context, _ Principal, q, c string) ([]Repository, string, error) {
	if q != "sample" || c != "cursor" {
		return nil, "", ErrDenied
	}
	return []Repository{f.repos[2]}, "next", nil
}
func (f *fixture) Write(context.Context, Binding, Operation) error {
	f.writes.Add(1)
	return f.writeErr
}
func want(t *testing.T, got, expected error) {
	t.Helper()
	if !errors.Is(got, expected) {
		t.Fatalf("got %v, want %v", got, expected)
	}
}
func (f *fixture) change(t *testing.T, version uint64, action Change, ids ...int64) {
	t.Helper()
	token, err := f.Begin(t.Context(), f.install.Scope, version, action, ids)
	want(t, err, nil)
	want(t, f.Finish(t.Context(), f.install.Scope, token, true), nil)
}
func (f *fixture) verify(t *testing.T, version uint64, all bool, ids ...int64) {
	t.Helper()
	v, _, err := f.Settings(t.Context(), f.install.Scope)
	want(t, err, nil)
	if v.Version != version || v.All != all || !slices.Equal(v.Selected, ids) {
		t.Fatalf("unexpected policy %+v", v)
	}
}

func TestSelectionAndLiveScope(t *testing.T) {
	f := setup()
	ctx, scope := t.Context(), f.install.Scope
	f.verify(t, 0, false)
	ids := []int64{3, 2, 2}
	token, err := f.Begin(ctx, scope, 0, Select, ids)
	want(t, err, nil)
	ids[0] = 99
	want(t, f.Finish(ctx, scope, token, true), nil)
	f.verify(t, 1, false, 2, 3)
	for _, confirm := range []bool{false, true} {
		token, err = f.Begin(ctx, scope, 1, Enable, nil)
		want(t, err, ErrExpand)
		expected := error(nil)
		if confirm {
			expected = ErrExpand
		}
		want(t, f.Finish(ctx, scope, token, confirm), expected)
		want(t, f.Finish(ctx, scope, token, true), ErrStale)
		f.verify(t, 1, false, 2, 3)
	}
	token, err = f.Begin(ctx, scope, 1, Enable, nil)
	want(t, err, ErrExpand)
	f.install.All = true
	want(t, f.Finish(ctx, scope, token, true), nil)
	if f.calls.Load() != 2 {
		t.Fatal("unexpected eager lookup")
	}
	f.add(4)
	f.binding.RepositoryID = 4
	want(t, f.CheckRead(ctx, f.binding.Claim, 4), nil)
	f.install.All = false
	delete(f.repos, 4)
	want(t, f.CheckRead(ctx, f.binding.Claim, 4), ErrDenied)
	delete(f.repos, 3)
	f.change(t, 2, Disable)
	f.verify(t, 3, false, 2)
	f.add(4)
	want(t, f.CheckRead(ctx, f.binding.Claim, 4), ErrDenied)
	f.change(t, 3, Select)
	f.verify(t, 4, false)
}

func TestManagerAndPicker(t *testing.T) {
	f := setup()
	ctx, scope := t.Context(), f.install.Scope
	page, next, err := f.Service.Search(ctx, scope, "sample", "cursor")
	want(t, err, nil)
	if len(page) != 1 || next != "next" {
		t.Fatal("missing page")
	}
	foreign := scope
	foreign.Workspace = "other"
	f.repos[2] = Repository{Scope: foreign, ID: 2, Name: "other"}
	_, _, err = f.Service.Search(ctx, scope, "sample", "cursor")
	want(t, err, ErrDenied)
	_, _, err = f.Settings(ctx, foreign)
	want(t, err, ErrDenied)
	f.actor.GitHubID = 9
	_, _, err = f.Settings(ctx, scope)
	want(t, err, ErrDenied)
	f.install.Scope = Scope{"w", Organization, 99, 20}
	_, _, err = f.Settings(ctx, f.install.Scope)
	want(t, err, ErrDenied)
	f.actor.Admin = true
	f.install.All = true
	f.change(t, 0, Enable)
	f.add(2)
	f.binding.Scope = f.install.Scope
	want(t, f.CheckRead(ctx, f.binding.Claim, 2), ErrDenied)
	f.binding.OrganizationApproved = true
	want(t, f.CheckRead(ctx, f.binding.Claim, 2), nil)
	f.install.Scope = scope
	f.actor.GitHubID = 1
	f.verify(t, 0, false)
}

func TestCallbackOrdering(t *testing.T) {
	f := setup()
	ctx, scope := t.Context(), f.install.Scope
	begin := func() string {
		token, err := f.Begin(ctx, scope, 0, Select, []int64{2})
		want(t, err, nil)
		return token
	}
	first := begin()
	f.actor.Session = "other"
	want(t, f.Finish(ctx, scope, first, true), ErrStale)
	f.actor.Session = "s"
	second := begin()
	want(t, f.Finish(ctx, scope, first, true), ErrStale)
	f.changes[Principal{scope, "a"}].expires = time.Time{}
	want(t, f.Finish(ctx, scope, second, true), ErrStale)
	entered, resume := make(chan struct{}), make(chan struct{})
	f.onRead = func() { close(entered); <-resume }
	token := begin()
	done := make(chan error, 1)
	go func() { done <- f.Finish(ctx, scope, token, true) }()
	<-entered
	want(t, f.Finish(ctx, scope, token, true), ErrStale)
	want(t, f.Finish(ctx, scope, begin(), false), nil)
	close(resume)
	want(t, <-done, ErrStale)
	f.verify(t, 0, false)
	f.onRead = nil
	f.change(t, 0, Select, 2)
	_, err := f.Begin(ctx, scope, 0, Select, nil)
	want(t, err, ErrStale)
}

func TestReauthorizeEachMount(t *testing.T) {
	for name, mutate := range map[string]func(*fixture){
		"member":        func(f *fixture) { f.binding.Initiator.Member = false },
		"owner":         func(f *fixture) { f.binding.Initiator.User = "b" },
		"consent":       func(f *fixture) { f.binding.PersonalConsent = false },
		"generation":    func(f *fixture) { f.binding.Generation++ },
		"runtime":       func(f *fixture) { f.binding.Runtime = "other" },
		"project":       func(f *fixture) { f.binding.Project = "other" },
		"operation":     func(f *fixture) { f.binding.Operation = Push },
		"installation":  func(f *fixture) { f.install.InstallationID++ },
		"account":       func(f *fixture) { f.install.AccountID++ },
		"disabled":      func(f *fixture) { f.install.Active = false },
		"repository":    func(f *fixture) { f.repos[2] = f.repos[3] },
		"transferred":   func(f *fixture) { r := f.repos[2]; r.AccountID++; f.repos[2] = r },
		"revoked":       func(f *fixture) { f.repoErr = ErrDenied },
		"during lookup": func(f *fixture) { f.onRead = func() { f.binding.Generation++ } },
	} {
		t.Run(name, func(t *testing.T) {
			f := setup()
			f.change(t, 0, Select, 2)
			claim := f.binding.Claim
			want(t, f.CheckRead(t.Context(), claim, 2), nil)
			mutate(f)
			want(t, f.CheckRead(t.Context(), claim, 2), ErrDenied)
			if f.orgCalls.Load() != 0 {
				t.Fatal("unexpected organization fallback")
			}
		})
	}
}

func TestWriteOnceAcrossHandoffs(t *testing.T) {
	for _, failure := range []error{nil, context.DeadlineExceeded} {
		f := setup()
		f.change(t, 0, Select, 2)
		f.binding.Operation = Push
		f.binding.EffectID = "publish"
		f.writeErr = failure
		ctx := t.Context()
		var wg sync.WaitGroup
		for range 12 {
			wg.Go(func() {
				err := f.Service.Write(ctx, f.binding.Claim, 2, Push)
				if failure != nil && err != ErrUncertain {
					t.Errorf("unexpected result %v", err)
				}
			})
		}
		wg.Wait()
		f.binding.Generation++
		f.binding.Runtime = "new"
		expected := ErrDuplicate
		if failure != nil {
			expected = ErrUncertain
		}
		want(t, f.Service.Write(ctx, f.binding.Claim, 2, Push), expected)
		if f.writes.Load() != 1 {
			t.Fatal("wrong dispatch count")
		}
	}
}

func TestDisablePreservesSelectionOnFailure(t *testing.T) {
	f := setup()
	f.change(t, 0, Select, 2, 3)
	f.install.All = true
	f.change(t, 1, Enable)
	ctx, scope := t.Context(), f.install.Scope
	token, err := f.Begin(ctx, scope, 2, Disable, nil)
	want(t, err, nil)
	f.repoErr = context.DeadlineExceeded
	want(t, f.Finish(ctx, scope, token, true), context.DeadlineExceeded)
	f.verify(t, 2, true, 2, 3)
	f.repoErr = nil
	want(t, f.Finish(ctx, scope, token, true), ErrStale)
	f.change(t, 2, Disable)
	f.verify(t, 3, false, 2, 3)
}

func TestEmptySelectionAndScopedPolicy(t *testing.T) {
	f := setup()
	f.install.All = true
	f.change(t, 0, Enable)
	f.change(t, 1, Disable)
	f.verify(t, 2, false)
	f.change(t, 2, Select, 2)
	f.install.InstallationID++
	f.verify(t, 0, false)
	f.install.InstallationID--
	f.actor.Workspace = "other"
	f.install.Workspace = "other"
	f.verify(t, 0, false)
}

func TestProjectURLRequiresCurrentPersonalSelection(t *testing.T) {
	f := setup()
	const url = "https://github.com/alice/sample"
	repo := f.repos[2]
	repo.ProjectURL = url
	f.repos[2] = repo
	check := func(expected string) {
		t.Helper()
		page, _, err := f.Service.Search(t.Context(), f.install.Scope, "sample", "cursor")
		if err != nil || len(page) != 1 || page[0].ProjectURL != expected {
			t.Fatalf("unexpected project link: %v, %v", page, err)
		}
	}
	check("")
	f.change(t, 0, Select, 3)
	check("")
	f.install.All = true
	f.change(t, 1, Enable)
	check(url)
	f.change(t, 2, Disable)
	check("")
	f.change(t, 3, Select, 2)
	check(url)
	f.change(t, 4, Select)
	check("")
}
