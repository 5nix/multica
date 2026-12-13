// Package teamfiles provides a private, single-process local file store.
package teamfiles

import (
	"context"
	"crypto/rand"
	"errors"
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
	ID    string `json:"id"`
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Scope Scope  `json:"scope"`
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
	files map[string]record
}

type record struct {
	File
	Workspace, Owner, Revision string
}

func (s *Service) current(ctx context.Context, ws string) (Member, error) {
	m, err := s.auth.Current(ctx, ws)
	if err != nil || ws == "" || m.Workspace != ws || m.User == "" || ctx.Err() != nil {
		return Member{}, ErrDenied
	}
	return m, nil
}

func (s *Service) allowed(ctx context.Context, m Member, scope Scope, write bool) bool {
	if ctx.Err() != nil || m.Workspace == "" || m.User == "" {
		return false
	}
	switch scope.Kind {
	case Personal:
		return scope.ProjectID == ""
	case Public:
		return scope.ProjectID == "" && (!write || m.Admin)
	case Project:
		return scope.ProjectID != "" && s.auth.ProjectAccess(ctx, m, scope.ProjectID, write) == nil
	}
	return false
}

func (s *Service) lookup(ctx context.Context, m Member, id string, write bool) (record, error) {
	r, ok := s.files[id]
	if !ok || r.Workspace != m.Workspace || (r.Scope.Kind == Personal && r.Owner != m.User) || !s.allowed(ctx, m, r.Scope, write) {
		return record{}, ErrDenied
	}
	return r, nil
}

func (s *Service) List(ctx context.Context, ws string, scope Scope) ([]File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.current(ctx, ws)
	if err != nil || !s.allowed(ctx, m, scope, false) {
		return nil, ErrDenied
	}
	files := []File{}
	for _, r := range s.files {
		if r.Workspace == ws && r.Scope == scope && (scope.Kind != Personal || r.Owner == m.User) {
			files = append(files, r.File)
		}
	}
	return files, nil
}

func (s *Service) Upload(ctx context.Context, ws string, scope Scope, name string, data []byte) (File, error) {
	if len(name) > 255 || !utf8.ValidString(name) || strings.TrimSpace(name) == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\:") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return File{}, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.current(ctx, ws)
	if err != nil || !s.allowed(ctx, m, scope, true) {
		return File{}, ErrDenied
	}
	r := record{File: File{ID: rand.Text(), Name: name, Size: int64(len(data)), Scope: scope}, Workspace: ws, Owner: m.User, Revision: rand.Text()}
	return s.save(r, data)
}

func (s *Service) Download(ctx context.Context, ws, id string) (File, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.current(ctx, ws)
	if err != nil {
		return File{}, nil, err
	}
	r, err := s.lookup(ctx, m, id, false)
	if err != nil {
		return File{}, nil, err
	}
	data, err := s.read(r)
	if err != nil {
		return File{}, nil, err
	}
	if current, err := s.current(ctx, ws); err != nil || current != m || !s.allowed(ctx, m, r.Scope, false) {
		return File{}, nil, ErrDenied
	}
	return r.File, data, nil
}

func (s *Service) Move(ctx context.Context, ws, id string, to Scope) (File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.current(ctx, ws)
	if err != nil {
		return File{}, err
	}
	r, err := s.lookup(ctx, m, id, true)
	if err != nil || !s.allowed(ctx, m, to, true) {
		return File{}, ErrDenied
	}
	data, err := s.read(r)
	if err != nil {
		return File{}, err
	}
	if current, err := s.current(ctx, ws); err != nil || current != m || !s.allowed(ctx, m, r.Scope, true) || !s.allowed(ctx, m, to, true) {
		return File{}, ErrDenied
	}
	r.Scope, r.Owner, r.Revision = to, m.User, rand.Text()
	return s.save(r, data)
}

func (s *Service) Delete(ctx context.Context, ws, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.current(ctx, ws)
	if err != nil {
		return err
	}
	if _, err = s.lookup(ctx, m, id, true); err != nil {
		return err
	}
	if s.root.Remove(id) != nil {
		return ErrStorage
	}
	delete(s.files, id)
	return nil
}

// CanWrite describes the current scope. Every mutation rechecks permissions.
func (s *Service) CanWrite(ctx context.Context, ws string, scope Scope) bool {
	m, err := s.current(ctx, ws)
	return err == nil && s.allowed(ctx, m, scope, true)
}
