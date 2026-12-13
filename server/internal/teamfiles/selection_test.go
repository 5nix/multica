package teamfiles

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reopenFiles(t *testing.T, s *Service, dir string, auth Authorizer) *Service {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := NewLocal(dir, auth)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { next.Close() })
	return next
}

func TestRestoreSelection(t *testing.T) {
	s, p, dir := fixture(t)
	ctx := t.Context()
	f := upload(t, s, mine)
	p.attempt.Node = "sensitive-node"
	_, err := s.Select(ctx, "w", "sensitive-task", f.ID)
	denied(t, err)
	p.attempt.Task = "sensitive-task"
	old, err := s.Select(ctx, "w", p.attempt.Task, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatal(entries, err)
	}
	for _, e := range entries {
		if e.Name() == f.ID {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		info, statErr := e.Info()
		if err != nil || statErr != nil || info.Mode().Perm() != 0600 {
			t.Fatal(err, statErr)
		}
		for _, sensitive := range []string{"private", "sample.txt", p.attempt.Node, p.attempt.Task} {
			if strings.Contains(e.Name()+string(b), sensitive) {
				t.Fatal("selection leaked metadata")
			}
		}
	}
	s = reopenFiles(t, s, dir, p)
	_, err = s.ReadTask(ctx, old)
	denied(t, err)
	initial := p.attempt
	restore := func() (Selection, error) { return s.Restore(ctx, "w", initial.Task, f.ID) }
	for _, change := range []func(*Attempt){
		func(a *Attempt) { a.Generation++ },
		func(a *Attempt) { a.Node = "other" },
		func(a *Attempt) { a.Audience = Scope{} },
		func(a *Attempt) { a.AudienceIncludesGuests = true },
		func(a *Attempt) { a.Synthetic = false },
		func(a *Attempt) { a.Managed = false },
	} {
		p.attempt = initial
		change(&p.attempt)
		_, err = restore()
		denied(t, err)
	}
	p.attempt = initial
	ref, err := restore()
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.ReadTask(ctx, ref)
	if err != nil || string(b) != "private" {
		t.Fatal(err)
	}
}

type handoffPolicy struct {
	*policy
	previous Attempt
}

func (p handoffPolicy) AuthorizeRebind(_ context.Context, previous, current Attempt) error {
	if previous != p.previous || current != p.attempt {
		return ErrDenied
	}
	return nil
}

func TestRebindSelection(t *testing.T) {
	s, p, dir := fixture(t)
	ctx := t.Context()
	f := upload(t, s, mine)
	old, err := s.Select(ctx, "w", "t", f.ID)
	if err != nil {
		t.Fatal(err)
	}
	previous := p.attempt
	p.attempt.Node = "next"
	p.attempt.Generation++
	rebind := func() (Selection, error) { return s.Rebind(ctx, "w", "t", f.ID, previous.Node, previous.Generation) }
	_, err = rebind()
	denied(t, err)
	s = reopenFiles(t, s, dir, handoffPolicy{p, Attempt{}})
	_, err = rebind()
	denied(t, err)
	s.auth = handoffPolicy{p, previous}
	_, err = s.Rebind(ctx, "w", "t", f.ID, "wrong", previous.Generation)
	denied(t, err)
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			ref, err := rebind()
			if err == nil && ref.proof.Expires != old.proof.Expires {
				t.Error("extended expiry")
			}
			results <- err
		}()
	}
	success := 0
	for range cap(results) {
		if err := <-results; err == nil {
			success++
		} else {
			denied(t, err)
		}
	}
	if success != 1 {
		t.Fatal(success)
	}
	s = reopenFiles(t, s, dir, handoffPolicy{p, previous})
	fresh, err := s.Restore(ctx, "w", "t", f.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := s.ReadTask(ctx, fresh); err != nil || string(b) != "private" {
		t.Fatal(err)
	}
	p.attempt = previous
	_, err = s.Restore(ctx, "w", "t", f.ID)
	denied(t, err)
	_, err = s.Select(ctx, "w", "t", f.ID)
	denied(t, err)
	_, err = s.Rebind(ctx, "w", "t", f.ID, "next", 2)
	denied(t, err)
}

func TestSelectionLifecycle(t *testing.T) {
	for _, mode := range []string{"move", "delete", "revoke", "membership", "ordinary", "workspace", "task", "peer", "corrupt", "expired", "link", "body"} {
		t.Run(mode, func(t *testing.T) {
			s, p, dir := fixture(t)
			ctx := t.Context()
			f := upload(t, s, project)
			p.attempt.Audience = project
			ref, err := s.Select(ctx, "w", "t", f.ID)
			if err != nil {
				t.Fatal(err)
			}
			r := s.files[f.ID].record
			path := filepath.Join(dir, selectionName(r, "t"))
			switch mode {
			case "move":
				if _, err = s.Move(ctx, "w", f.ID, mine); err == nil {
					_, err = s.Move(ctx, "w", f.ID, project)
				}
			case "delete":
				err = s.Delete(ctx, "w", f.ID)
			case "revoke":
				delete(p.permissions, "p")
			case "membership":
				p.revoked = true
			case "ordinary":
				p.ordinary = true
			case "workspace":
				p.actor.Workspace = "other"
				p.attempt.Initiator = p.actor
			case "task":
				p.attempt.Task = "other"
			case "peer":
				p.actor.User = "b"
				p.attempt.Initiator = p.actor
				s.auth = projectPolicy{p}
			case "corrupt":
				err = os.WriteFile(path, []byte("partial"), 0600)
			case "expired":
				proof := ref.proof
				proof.Expires = time.Now().Add(-time.Minute).UnixNano()
				proof.Binding = proof.binding(r, p.attempt)
				data, _ := json.Marshal(proof)
				err = os.WriteFile(path, data, 0600)
			case "link":
				if err = os.Rename(path, path+".other"); err == nil {
					err = os.Symlink(filepath.Base(path)+".other", path)
				}
			case "body":
				file := filepath.Join(dir, f.ID)
				data, e := os.ReadFile(file)
				if e != nil {
					t.Fatal(e)
				}
				data[len(data)-1] ^= 1
				err = os.WriteFile(file, data, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if b, err := s.ReadTask(ctx, ref); err != ErrDenied || b != nil {
				t.Fatal(err)
			}
			s = reopenFiles(t, s, dir, s.auth)
			_, err = s.Restore(ctx, p.actor.Workspace, p.attempt.Task, f.ID)
			denied(t, err)
		})
	}
}

func TestSelectionRepeatedAndRevokedDuringRestore(t *testing.T) {
	s, p, dir := fixture(t)
	ctx := t.Context()
	f := upload(t, s, mine)
	ref, err := s.Select(ctx, "w", "t", f.ID)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.Select(ctx, "w", "t", f.ID)
	if err != nil || again != ref {
		t.Fatal("repeat selection changed binding", err)
	}
	if _, err = s.ReadTask(ctx, ref); err != nil {
		t.Fatal(err)
	}
	s = reopenFiles(t, s, dir, p)
	p.revokeAt = p.reads + 2
	_, err = s.Restore(ctx, "w", "t", f.ID)
	denied(t, err)
}

func TestSelectionCannotBeCopiedToAnotherTask(t *testing.T) {
	s, p, dir := fixture(t)
	ctx := t.Context()
	f := upload(t, s, mine)
	if _, err := s.Select(ctx, "w", "t", f.ID); err != nil {
		t.Fatal(err)
	}
	r := s.files[f.ID].record
	data, err := os.ReadFile(filepath.Join(dir, selectionName(r, "t")))
	if err != nil {
		t.Fatal(err)
	}
	p.attempt.Task = "other"
	if err = os.WriteFile(filepath.Join(dir, selectionName(r, "other")), data, 0600); err != nil {
		t.Fatal(err)
	}
	s = reopenFiles(t, s, dir, p)
	_, err = s.Restore(ctx, "w", "other", f.ID)
	denied(t, err)
}

type liveSelectionPolicy struct{ *policy }

func (liveSelectionPolicy) VerifyIsolation(context.Context, Attempt) error { return nil }

func TestLivePersonalSelectionCannotRestore(t *testing.T) {
	s, p, dir := fixture(t)
	ctx := t.Context()
	f := upload(t, s, mine)
	p.attempt.Synthetic = false
	auth := liveSelectionPolicy{p}
	s = reopenFiles(t, s, dir, auth)
	revision, err := s.Revision(ctx, "w", f.ID)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.SelectRevision(ctx, "w", "t", f.ID, revision)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := s.ReadTask(ctx, ref); err != nil || string(data) != "private" {
		t.Fatal(err)
	}
	// Simulate a valid sidecar retained from an earlier service version.
	name := filepath.Join(dir, selectionName(s.files[f.ID].record, "t"))
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatal("personal consent persisted")
	}
	data, err := json.Marshal(ref.proof)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	s = reopenFiles(t, s, dir, auth)
	if _, err = s.Restore(ctx, "w", "t", f.ID); err == nil {
		t.Fatal("restored a live personal grant after restart")
	}
}
