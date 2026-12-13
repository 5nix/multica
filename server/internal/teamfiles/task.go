package teamfiles

import "context"

// TaskAuthorizer is optional. ResolveTask must verify active task ownership,
// current initiator membership, node registration, isolation, generation and
// the complete output audience. For reads it must also authenticate the
// caller as that exact active attempt. Never accept these fields from a client.
type TaskAuthorizer interface {
	ResolveTask(ctx context.Context, workspace, task string, read bool) (Attempt, error)
}

type Attempt struct {
	Initiator          Member
	Task, Node         string
	Generation         uint64
	Synthetic, Managed bool
	Audience           Scope
}

// Selection is an in-process reference, never a serialized bearer credential.
type Selection struct {
	service      *Service
	id, revision string
	attempt      Attempt
}

func (s *Service) resolve(ctx context.Context, ws, task, id string, read bool) (Selection, error) {
	auth, ok := s.auth.(TaskAuthorizer)
	if !ok || task == "" || ws == "" {
		return Selection{}, ErrDenied
	}
	a, err := auth.ResolveTask(ctx, ws, task, read)
	if err != nil || a.Task != task || a.Initiator.Workspace != ws || a.Node == "" || a.Generation == 0 || !a.Synthetic || !a.Managed {
		return Selection{}, ErrDenied
	}
	r, err := s.lookup(ctx, a.Initiator, id, false)
	if err != nil {
		return Selection{}, ErrDenied
	}
	switch a.Audience.Kind {
	case Personal:
		if a.Audience.ProjectID != "" {
			return Selection{}, ErrDenied
		}
	case Project:
		if r.Scope.Kind == Personal || (r.Scope.Kind == Project && r.Scope != a.Audience) || !s.allowed(ctx, a.Initiator, a.Audience, false) {
			return Selection{}, ErrDenied
		}
	case Public:
		if r.Scope != a.Audience {
			return Selection{}, ErrDenied
		}
	default:
		return Selection{}, ErrDenied
	}
	return Selection{s, id, r.Revision, a}, nil
}

func (s *Service) Select(ctx context.Context, ws, task, id string) (Selection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.current(ctx, ws)
	if err != nil {
		return Selection{}, err
	}
	ref, err := s.resolve(ctx, ws, task, id, false)
	if err != nil || m != ref.attempt.Initiator {
		return Selection{}, ErrDenied
	}
	return ref, nil
}

func (s *Service) ReadTask(ctx context.Context, ref Selection) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ref.service != s {
		return nil, ErrDenied
	}
	check := func() bool {
		current, err := s.resolve(ctx, ref.attempt.Initiator.Workspace, ref.attempt.Task, ref.id, true)
		return err == nil && current == ref
	}
	if !check() {
		return nil, ErrDenied
	}
	data, err := s.read(s.files[ref.id])
	if err != nil {
		return nil, err
	}
	if !check() {
		return nil, ErrDenied
	}
	return data, nil
}
