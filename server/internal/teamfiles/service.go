// Package teamfiles provides a private, single-process local file store.
package teamfiles

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

var (
	ErrDenied  = errors.New("file access denied")
	ErrInvalid = errors.New("invalid file name")
	ErrStorage = errors.New("file storage unavailable")
)

type Kind string

const (
	Personal Kind = "personal"
	Project  Kind = "project"
	Public   Kind = "public"
)

// Scope never accepts a personal owner from a request.
type Scope struct {
	Kind      Kind   `json:"kind"`
	ProjectID string `json:"project_id,omitempty"`
}

type File struct {
	CanManage bool   `json:"can_manage"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Scope     Scope  `json:"scope"`
}

type Member struct {
	Workspace, User string
	Admin           bool
}

// Authorizer must resolve the authenticated human and current membership from
// server state. ProjectAccess checks that exact workspace, project and user,
// including on behalf of an initiator during a task read. A write requires
// both read and modification rights. Errors deny access.
type Authorizer interface {
	Current(ctx context.Context, workspace string) (Member, error)
	ProjectAccess(ctx context.Context, member Member, projectID string, write bool) error
}

type Service struct {
	mu    sync.Mutex
	root  *os.Root
	auth  Authorizer
	dir   *os.File
	files map[string]*object
}

// An object is replaced on every move. Its record is immutable.
type object struct {
	mu sync.Mutex
	record
}

type record struct {
	ID                         string `json:"id"`
	Name                       string `json:"name"`
	Size                       int64  `json:"size"`
	Scope                      Scope  `json:"scope"`
	Workspace, Owner, Revision string
}

func (r record) file(manage bool) File {
	return File{ID: r.ID, Name: r.Name, Size: r.Size, Scope: r.Scope, CanManage: manage}
}

func (r record) manager(m Member) bool {
	return r.Owner == m.User || m.Admin
}

// Never wait for an object while holding the index lock. A waiter must
// discard its snapshot if another operation moved or deleted the file.
func (s *Service) lock(ws, id string) (*object, error) {
	s.mu.Lock()
	o := s.files[id]
	s.mu.Unlock()
	if o == nil || o.Workspace != ws {
		return nil, ErrDenied
	}
	o.mu.Lock()
	s.mu.Lock()
	live := s.files[id] == o
	s.mu.Unlock()
	if !live {
		o.mu.Unlock()
		return nil, ErrDenied
	}
	return o, nil
}

func (s *Service) current(ctx context.Context, ws string) (Member, error) {
	m, err := s.auth.Current(ctx, ws)
	if err != nil || ws == "" || m.Workspace != ws || m.User == "" || ctx.Err() != nil {
		return Member{}, ErrDenied
	}
	return m, nil
}

func (s *Service) allowed(ctx context.Context, m Member, scope Scope, write bool) bool {
	if ctx.Err() != nil || m.Workspace == "" || m.User == "" || !scope.valid() {
		return false
	}
	switch scope.Kind {
	case Personal:
		return true
	case Public:
		return !write || m.Admin
	case Project:
		return s.auth.ProjectAccess(ctx, m, scope.ProjectID, write) == nil && ctx.Err() == nil
	}
	return false
}

func (s *Service) accessible(ctx context.Context, m Member, r record, write bool) bool {
	return r.Workspace == m.Workspace && (r.Scope.Kind != Personal || r.Owner == m.User) && (!write || r.manager(m)) && s.allowed(ctx, m, r.Scope, write)
}

func (s *Service) List(ctx context.Context, ws string, scope Scope) ([]File, error) {
	m, err := s.current(ctx, ws)
	if err != nil || !s.allowed(ctx, m, scope, false) {
		return nil, ErrDenied
	}
	writable := s.allowed(ctx, m, scope, true)
	s.mu.Lock()
	defer s.mu.Unlock()
	files := []File{}
	for _, r := range s.files {
		if r.Workspace == ws && r.Scope == scope && (scope.Kind != Personal || r.Owner == m.User) {
			files = append(files, r.file(writable && r.manager(m)))
		}
	}
	return files, nil
}

func validName(name string) bool {
	return len(name) <= 255 && utf8.ValidString(name) && strings.TrimSpace(name) != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, "/\\:") && strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) }) < 0
}

func (s *Service) Upload(ctx context.Context, ws string, scope Scope, name string, data []byte) (File, error) {
	return s.UploadReader(ctx, ws, scope, name, bytes.NewReader(data), int64(len(data)))
}

func (s *Service) UploadReader(ctx context.Context, ws string, scope Scope, name string, src io.Reader, size int64) (File, error) {
	if !validName(name) || size < 0 || src == nil {
		return File{}, ErrInvalid
	}
	m, err := s.current(ctx, ws)
	if err != nil || !s.allowed(ctx, m, scope, true) {
		return File{}, ErrDenied
	}
	r := record{ID: rand.Text(), Name: name, Size: size, Scope: scope, Workspace: ws, Owner: m.User, Revision: rand.Text()}
	return s.save(r, src, func() bool {
		current, err := s.current(ctx, ws)
		return err == nil && current == m && s.allowed(ctx, m, scope, true)
	})
}

func (s *Service) Download(ctx context.Context, ws, id string) (File, []byte, error) {
	o, err := s.lock(ws, id)
	if err != nil {
		return File{}, nil, err
	}
	defer o.mu.Unlock()
	m, err := s.current(ctx, ws)
	if err != nil {
		return File{}, nil, err
	}
	r := o.record
	if !s.accessible(ctx, m, r, false) {
		return File{}, nil, ErrDenied
	}
	data, err := s.read(r)
	if err != nil {
		return File{}, nil, err
	}
	if current, err := s.current(ctx, ws); err != nil || current != m || !s.allowed(ctx, m, r.Scope, false) {
		return File{}, nil, ErrDenied
	}
	return r.file(false), data, nil
}

func (s *Service) Move(ctx context.Context, ws, id string, to Scope) (File, error) {
	o, err := s.lock(ws, id)
	if err != nil {
		return File{}, err
	}
	defer o.mu.Unlock()
	m, err := s.current(ctx, ws)
	if err != nil || !s.accessible(ctx, m, o.record, true) || !s.allowed(ctx, m, to, true) {
		return File{}, ErrDenied
	}
	f, src, err := s.open(o.record)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	r := o.record
	r.Scope, r.Owner, r.Revision = to, m.User, rand.Text()
	return s.save(r, src, func() bool {
		current, err := s.current(ctx, ws)
		return err == nil && current == m && s.accessible(ctx, m, o.record, true) && s.allowed(ctx, m, to, true)
	})
}

func (s *Service) Delete(ctx context.Context, ws, id string) error {
	o, err := s.lock(ws, id)
	if err != nil {
		return err
	}
	defer o.mu.Unlock()
	m, err := s.current(ctx, ws)
	if err != nil || !s.accessible(ctx, m, o.record, true) {
		return ErrDenied
	}
	if s.root.Remove(id) != nil {
		return ErrStorage
	}
	s.mu.Lock()
	delete(s.files, id)
	s.mu.Unlock()
	return s.syncDir()
}

// CanWrite describes the current scope. Every mutation rechecks permissions.
func (s *Service) CanWrite(ctx context.Context, ws string, scope Scope) bool {
	m, err := s.current(ctx, ws)
	return err == nil && s.allowed(ctx, m, scope, true)
}

func (scope Scope) valid() bool {
	return (scope.Kind == Personal || scope.Kind == Public) && scope.ProjectID == "" || scope.Kind == Project && scope.ProjectID != ""
}
