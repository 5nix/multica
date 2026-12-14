package teamfiles

import (
	"context"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type projectPolicy struct{ *policy }

func (p projectPolicy) ProjectAccess(ctx context.Context, m Member, id string, write bool) error {
	m.User = "a"
	return p.policy.ProjectAccess(ctx, m, id, write)
}

func TestProjectPeer(t *testing.T) {
	s, p, _ := fixture(t)
	s.auth = projectPolicy{p}
	f := upload(t, s, project)
	p.actor.User = "b"
	own := upload(t, s, project)
	check := func(peer, owner bool) {
		t.Helper()
		files, err := s.List(t.Context(), "w", project)
		if err != nil || len(files) != 2 {
			t.Fatal(files, err)
		}
		for _, file := range files {
			if file.CanManage != map[string]bool{f.ID: peer, own.ID: owner}[file.ID] {
				t.Fatal(file)
			}
		}
	}
	check(false, true)
	_, err := s.Move(t.Context(), "w", f.ID, mine)
	denied(t, err)
	denied(t, s.Delete(t.Context(), "w", f.ID))
	p.actor.Admin = true
	p.permissions["p"] = "read"
	check(false, false)
	denied(t, s.Delete(t.Context(), "w", f.ID))
	p.permissions["p"] = "write"
	check(true, true)
	if err := s.Delete(t.Context(), "w", f.ID); err != nil {
		t.Fatal(err)
	}
}

func TestLiveInitiator(t *testing.T) {
	s, p, _ := fixture(t)
	f := upload(t, s, mine)
	ref, err := s.Select(t.Context(), "w", "t", f.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.actor.User = "b"
	_, err = s.ReadTask(t.Context(), ref)
	denied(t, err)
}

func TestProjectTaskRejectsPublic(t *testing.T) {
	s, p, _ := fixture(t)
	p.actor.Admin = true
	p.attempt.Initiator = p.actor
	p.attempt.Audience = project
	f := upload(t, s, shared)
	_, err := s.Select(t.Context(), "w", "t", f.ID)
	denied(t, err)
}

type blockedPolicy struct {
	*policy
	started, release chan struct{}
}

func (p blockedPolicy) Current(_ context.Context, ws string) (Member, error) {
	if ws == "blocked" {
		close(p.started)
		<-p.release
	}
	return Member{Workspace: ws, User: "a"}, nil
}

func TestUnrelatedWorkspaceProgress(t *testing.T) {
	s, p, _ := fixture(t)
	b := blockedPolicy{p, make(chan struct{}), make(chan struct{})}
	s.auth = b
	done := make(chan struct{})
	go func() { defer close(done); s.List(t.Context(), "blocked", mine) }()
	<-b.started
	result := make(chan error, 1)
	go func() { _, err := s.Upload(t.Context(), "w", mine, "sample", nil); result <- err }()
	select {
	case err := <-result:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Error("unrelated upload blocked")
	}
	close(b.release)
	<-done
}

type revokeReader struct{ p *policy }

func (r revokeReader) Read([]byte) (int, error) {
	r.p.permissions["p"] = "read"
	return 0, io.EOF
}

func TestUploadReaderValidation(t *testing.T) {
	s, p, dir := fixture(t)
	for _, size := range []int64{-1, 0, 2, 4} {
		if _, err := s.UploadReader(t.Context(), "w", project, "sample", strings.NewReader("abc"), size); err != ErrInvalid {
			t.Fatal(size, err)
		}
	}
	_, err := s.UploadReader(t.Context(), "w", project, "sample", io.MultiReader(strings.NewReader("abc"), revokeReader{p}), 3)
	denied(t, err)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	files, err := s.List(t.Context(), "w", project)
	if err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}

func TestLocalRecovery(t *testing.T) {
	s, p, dir := fixture(t)
	healthy := upload(t, s, mine)
	bad := upload(t, s, mine)
	data, err := os.ReadFile(filepath.Join(dir, healthy.ID))
	if err != nil || strings.Contains(string(data), "can_manage") {
		t.Fatal(err, string(data))
	}
	stage := filepath.Join(dir, stagePrefix+rand.Text())
	legacy := filepath.Join(dir, ".stage-"+rand.Text())
	if err := os.WriteFile(legacy, data, 0600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(dir, ".stage-"+rand.Text())
	link := filepath.Join(dir, stagePrefix+rand.Text())
	if err := os.Symlink(unrelated, link); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{stage, unrelated, filepath.Join(dir, bad.ID)} {
		if err := os.WriteFile(name, []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if second, err := NewLocal(dir, p); err != ErrStorage {
		if second != nil {
			second.Close()
		}
		t.Fatal("directory lock", err)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewLocal(dir, p)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatal("stage remains", err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("legacy stage remains", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal(err)
	}
	files, err := reopened.List(t.Context(), "w", mine)
	if err != nil || len(files) != 1 || files[0] != healthy {
		t.Fatal(files, err)
	}
	_, body, err := reopened.Download(t.Context(), "w", healthy.ID)
	if err != nil || string(body) != "private" {
		t.Fatal(err)
	}
}
