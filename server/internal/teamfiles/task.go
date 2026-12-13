package teamfiles

import "context"

// TaskAuthorizer is optional. ResolveTask must verify active task ownership,
// current initiator membership, node registration, isolation, generation and
// the complete output audience. For reads it must also authenticate the
// caller as that exact active attempt. Set AudienceIncludesGuests if any
// guest can see the output and return an error if the audience is unknown.
// Never accept these fields from a client.
type TaskAuthorizer interface {
	ResolveTask(ctx context.Context, workspace, task string, read bool) (Attempt, error)
}

type Attempt struct {
	Initiator              Member
	Task, Node             string
	Generation             uint64
	Synthetic, Managed     bool
	Audience               Scope
	AudienceIncludesGuests bool
}

// Selection is an in-process reference, never a serialized bearer credential.
type Selection struct {
	service      *Service
	id, revision string
	attempt      Attempt
}

func (s *Service) resolve(ctx context.Context, ws, task string, r record, read bool) (Selection, error) {
	auth, ok := s.auth.(TaskAuthorizer)
	if !ok || task == "" || ws == "" {
		return Selection{}, ErrDenied
	}
	a, err := auth.ResolveTask(ctx, ws, task, read)
	if err != nil || a.Task != task || a.Initiator.Workspace != ws || a.Node == "" || a.Generation == 0 || !a.Synthetic || !a.Managed {
		return Selection{}, ErrDenied
	}
	m, err := s.current(ctx, ws)
	if err != nil || m != a.Initiator || a.AudienceIncludesGuests || !s.accessible(ctx, m, r, false) {
		return Selection{}, ErrDenied
	}
	switch a.Audience.Kind {
	case Personal:
		if a.Audience.ProjectID != "" {
			return Selection{}, ErrDenied
		}
	case Project, Public:
		if r.Scope != a.Audience {
			return Selection{}, ErrDenied
		}
	default:
		return Selection{}, ErrDenied
	}
	return Selection{s, r.ID, r.Revision, a}, nil
}

func (s *Service) Select(ctx context.Context, ws, task, id string) (Selection, error) {
	o, err := s.lock(ws, id)
	if err != nil {
		return Selection{}, err
	}
	defer o.mu.Unlock()
	return s.resolve(ctx, ws, task, o.record, false)
}

func (s *Service) ReadTask(ctx context.Context, ref Selection) ([]byte, error) {
	if ref.service != s {
		return nil, ErrDenied
	}
	o, err := s.lock(ref.attempt.Initiator.Workspace, ref.id)
	if err != nil {
		return nil, err
	}
	defer o.mu.Unlock()
	check := func() bool {
		current, err := s.resolve(ctx, ref.attempt.Initiator.Workspace, ref.attempt.Task, o.record, true)
		return err == nil && current == ref
	}
	if !check() {
		return nil, ErrDenied
	}
	data, err := s.read(o.record)
	if err != nil {
		return nil, err
	}
	if !check() {
		return nil, ErrDenied
	}
	return data, nil
}
