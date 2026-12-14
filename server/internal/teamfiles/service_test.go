package teamfiles

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var (
	mine    = Scope{Kind: Personal}
	shared  = Scope{Kind: Public}
	project = Scope{Kind: Project, ProjectID: "p"}
)

type policy struct {
	actor             Member
	attempt           Attempt
	permissions       map[string]string
	revoked, ordinary bool
	reads             int
	revokeAt          int
}

func (p *policy) Current(context.Context, string) (Member, error) {
	if p.revoked {
		return Member{}, ErrDenied
	}
	return p.actor, nil
}
func (p *policy) ProjectAccess(_ context.Context, m Member, id string, write bool) error {
	permission := p.permissions[id]
	if m.Workspace != "w" || m.User != "a" || (permission != "write" && (write || permission != "read")) {
		return ErrDenied
	}
	return nil
}
func (p *policy) ResolveTask(_ context.Context, _, _ string, read bool) (Attempt, error) {
	if read {
		p.reads++
		if p.ordinary || p.reads == p.revokeAt {
			return Attempt{}, ErrDenied
		}
	}
	if p.revoked {
		return Attempt{}, ErrDenied
	}
	return p.attempt, nil
}

func fixture(t *testing.T) (*Service, *policy, string) {
	t.Helper()
	m := Member{Workspace: "w", User: "a"}
	p := &policy{actor: m, attempt: Attempt{Initiator: m, Task: "t", Node: "n", Generation: 1, Managed: true, Synthetic: true, Audience: mine}, permissions: map[string]string{"p": "write"}}
	dir := filepath.Join(t.TempDir(), "objects")
	s, err := NewLocal(dir, p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, p, dir
}

func upload(t *testing.T, s *Service, scope Scope) File {
	t.Helper()
	f, err := s.Upload(t.Context(), "w", scope, "sample.txt", []byte("private"))
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func denied(t *testing.T, err error) {
	t.Helper()
	if err != ErrDenied {
		t.Fatalf("expected denial, got %v", err)
	}
}

func TestIsolation(t *testing.T) {
	s, p, dir := fixture(t)
	ctx := t.Context()
	f := upload(t, s, mine)
	other := upload(t, s, mine)
	b, err := json.Marshal(f)
	if err != nil || f.ID == other.ID || len(f.ID) < 20 || strings.Contains(string(b), dir) || strings.Contains(string(b), "Owner") {
		t.Fatalf("unsafe metadata %s", b)
	}
	for _, name := range []string{"", "..", "../x", "a\\b", "a\nb", "/tmp/x", "C:x", "file\u202Etxt", "a\u2066b", "x\u061c"} {
		if _, err := s.Upload(ctx, "w", mine, name, nil); err != ErrInvalid {
			t.Fatalf("accepted %q", name)
		}
	}
	for _, m := range []Member{{"w", "b", true}, {"other", "a", true}} {
		p.actor = m
		files, err := s.List(ctx, m.Workspace, mine)
		if err != nil || len(files) != 0 {
			t.Fatal(files, err)
		}
		_, _, err = s.Download(ctx, m.Workspace, f.ID)
		denied(t, err)
		_, err = s.Move(ctx, m.Workspace, f.ID, shared)
		denied(t, err)
		denied(t, s.Delete(ctx, m.Workspace, f.ID))
	}
	_, err = s.List(ctx, "w", mine)
	denied(t, err)
	p.actor = p.attempt.Initiator
	_, _, err = s.Download(ctx, "w", "../"+f.ID)
	denied(t, err)
	_, err = s.List(ctx, "w", Scope{Kind: Personal, ProjectID: "p"})
	denied(t, err)
	p.revoked = true
	_, _, err = s.Download(ctx, "w", f.ID)
	denied(t, err)
}

func TestMoveAndRestart(t *testing.T) {
	s, p, dir := fixture(t)
	ctx := t.Context()
	f := upload(t, s, project)
	p.permissions["p"] = "read"
	_, err := s.Move(ctx, "w", f.ID, mine)
	denied(t, err)
	denied(t, s.Delete(ctx, "w", f.ID))
	_, err = s.Upload(ctx, "w", project, "x", nil)
	denied(t, err)
	p.permissions["p"] = "write"
	_, err = s.Move(ctx, "w", f.ID, Scope{Project, "q"})
	denied(t, err)
	_, err = s.Move(ctx, "w", f.ID, shared)
	denied(t, err)
	_, err = s.Upload(ctx, "w", shared, "x", nil)
	denied(t, err)
	p.actor.Admin = true
	delete(p.permissions, "p")
	_, err = s.Move(ctx, "w", f.ID, shared)
	denied(t, err)
	p.permissions["p"] = "write"
	moved, err := s.Move(ctx, "w", f.ID, shared)
	if err != nil || moved.ID != f.ID || moved.Scope != shared || !moved.CanManage {
		t.Fatal(moved, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewLocal(dir, p)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	p.actor = Member{"w", "b", false}
	moved.CanManage = false
	files, err := reopened.List(ctx, "w", shared)
	if err != nil || len(files) != 1 || files[0] != moved {
		t.Fatal(files, err)
	}
	_, data, err := reopened.Download(ctx, "w", f.ID)
	if err != nil || string(data) != "private" {
		t.Fatal(err)
	}
	_, err = reopened.Move(ctx, "w", f.ID, mine)
	denied(t, err)
	denied(t, reopened.Delete(ctx, "w", f.ID))
	p.actor.Admin = true
	if err = reopened.Delete(ctx, "w", f.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err = reopened.Download(ctx, "w", f.ID)
	denied(t, err)
}

func TestTaskFencing(t *testing.T) {
	s, p, _ := fixture(t)
	ctx := t.Context()
	f := upload(t, s, mine)
	ref, err := s.Select(ctx, "w", "t", f.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := s.ReadTask(ctx, ref)
	if err != nil || string(data) != "private" {
		t.Fatal(err)
	}
	initial := p.attempt
	for _, change := range []func(*Attempt){
		func(a *Attempt) { a.AudienceIncludesGuests = true },
		func(a *Attempt) { a.Managed = false },
		func(a *Attempt) { a.Synthetic = false },
		func(a *Attempt) { a.Generation = 0 },
		func(a *Attempt) { a.Initiator.User = "b" },
		func(a *Attempt) { a.Initiator.Workspace = "other" },
		func(a *Attempt) { a.Task = "other" },
		func(a *Attempt) { a.Audience = shared },
		func(a *Attempt) { a.Audience = project },
		func(a *Attempt) { a.Audience = Scope{} },
	} {
		p.attempt = initial
		change(&p.attempt)
		_, err = s.Select(ctx, "w", "t", f.ID)
		denied(t, err)
		_, err = s.ReadTask(ctx, ref)
		denied(t, err)
	}
	p.attempt = initial
	p.attempt.Generation++
	_, err = s.ReadTask(ctx, ref)
	denied(t, err)
	p.attempt = initial
	p.attempt.Node = "other"
	_, err = s.ReadTask(ctx, ref)
	denied(t, err)
	p.attempt = initial
	p.ordinary = true
	_, err = s.ReadTask(ctx, ref)
	denied(t, err)
	p.ordinary = false
	p.revoked = true
	_, err = s.ReadTask(ctx, ref)
	denied(t, err)
	p.revoked = false
	p.revokeAt = p.reads + 2
	data, err = s.ReadTask(ctx, ref)
	denied(t, err)
	if data != nil {
		t.Fatal("returned bytes after revocation")
	}
	for _, scope := range []Scope{project, mine} {
		if _, err = s.Move(ctx, "w", f.ID, scope); err != nil {
			t.Fatal(err)
		}
	}
	_, err = s.ReadTask(ctx, ref)
	denied(t, err)
}

func TestProjectRevocation(t *testing.T) {
	s, p, _ := fixture(t)
	ctx := t.Context()
	f := upload(t, s, project)
	p.attempt.Audience = project
	ref, err := s.Select(ctx, "w", "t", f.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.permissions["q"] = "write"
	p.attempt.Audience = Scope{Project, "q"}
	_, err = s.Select(ctx, "w", "t", f.ID)
	denied(t, err)
	p.attempt.Audience = project
	delete(p.permissions, "p")
	_, err = s.ReadTask(ctx, ref)
	denied(t, err)
	_, _, err = s.Download(ctx, "w", f.ID)
	denied(t, err)
	_, err = s.List(ctx, "w", project)
	denied(t, err)
}

func TestLocalRejectsLink(t *testing.T) {
	s, _, dir := fixture(t)
	f := upload(t, s, mine)
	path := filepath.Join(dir, f.ID)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing"), path); err != nil {
		t.Skip(err)
	}
	if _, data, err := s.Download(t.Context(), "w", f.ID); err != ErrStorage || data != nil {
		t.Fatal(err)
	}
}

func TestSelectionRequiresTrustedAdapterAndLiveFile(t *testing.T) {
	s, p, _ := fixture(t)
	ctx := t.Context()
	f := upload(t, s, mine)
	s.auth = struct{ Authorizer }{p}
	_, err := s.Select(ctx, "w", "t", f.ID)
	denied(t, err)
	s.auth = p
	ref, err := s.Select(ctx, "w", "t", f.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, "w", f.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.ReadTask(ctx, ref)
	denied(t, err)
	_, err = s.ReadTask(ctx, Selection{})
	denied(t, err)
}
