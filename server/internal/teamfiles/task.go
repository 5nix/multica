package teamfiles

import (
	"bytes"
	"context"
)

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

// Selection is local to one service. Restore creates a fresh reference from
// the persisted binding after authenticating the active attempt.
type Selection struct {
	service      *Service
	id, revision string
	attempt      Attempt
	proof        selectionProof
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
	return Selection{service: s, id: r.ID, revision: r.Revision, attempt: a}, nil
}

func (s *Service) Select(ctx context.Context, ws, task, id string) (Selection, error) {
	o, err := s.lock(ws, id)
	if err != nil {
		return Selection{}, err
	}
	defer o.mu.Unlock()
	ref, err := s.resolve(ctx, ws, task, o.record, false)
	if err != nil {
		return Selection{}, err
	}
	return s.persist(ctx, o.record, ref, nil)
}

func (s *Service) checkReader(ctx context.Context, r record, ref Selection) bool {
	current, err := s.resolve(ctx, r.Workspace, ref.attempt.Task, r, true)
	if err != nil || current.attempt != ref.attempt || current.revision != ref.revision {
		return false
	}
	p, err := s.proof(selectionName(r, ref.attempt.Task))
	return err == nil && p == ref.proof && p.valid(r, ref.attempt)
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
	if !s.checkReader(ctx, o.record, ref) {
		return nil, ErrDenied
	}
	data, err := s.read(o.record)
	if err != nil {
		return nil, err
	}
	h := contentHash(o.record)
	h.Write(data)
	if !bytes.Equal(h.Sum(nil), ref.proof.Content[:]) || !s.checkReader(ctx, o.record, ref) {
		return nil, ErrDenied
	}
	return data, nil
}
