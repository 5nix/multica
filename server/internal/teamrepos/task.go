package teamrepos

import (
	"context"
	"slices"
)

type Operation string

const (
	Read     Operation = "read"
	Push     Operation = "push"
	CreatePR Operation = "create_pr"
)

type Claim struct {
	Workspace, Task, Project, Agent, Runtime string
	Generation                               uint64
}

// Binding is supplied only by Identity. Initiator is the current membership of
// the original requester. EffectID identifies one logical write across retries.
type Binding struct {
	Claim
	Scope                                 Scope
	Initiator                             Actor
	RepositoryID                          int64
	Operation                             Operation
	PersonalConsent, OrganizationApproved bool
	EffectID                              string
}

type effect struct{ workspace, task, id string }

func (s *Service) authorize(ctx context.Context, claim Claim, id int64, op Operation) (Binding, error) {
	if claim.Workspace == "" || claim.Task == "" || claim.Project == "" || claim.Agent == "" || claim.Runtime == "" || claim.Generation == 0 || id <= 0 {
		return Binding{}, ErrDenied
	}
	b, err := s.identity.Resolve(ctx, claim, op)
	if err != nil {
		return Binding{}, err
	}
	if b.Claim != claim || b.Scope.Workspace != claim.Workspace || b.RepositoryID != id || b.Operation != op {
		return Binding{}, ErrDenied
	}
	p, _, err := principalFor(b.Scope, b.Initiator, false)
	if err != nil || (p.Source == Personal && !b.PersonalConsent) || (p.Source == Organization && !b.OrganizationApproved) {
		return Binding{}, ErrDenied
	}
	v := s.snapshot(p)
	if !v.All && !slices.Contains(v.Selected, id) {
		return Binding{}, ErrDenied
	}
	if _, err = s.installation(ctx, p); err != nil {
		return Binding{}, err
	}
	if err = s.check(ctx, p, id, op); err != nil {
		return Binding{}, err
	}
	current, err := s.identity.Resolve(ctx, claim, op)
	if err != nil {
		return Binding{}, err
	}
	if current != b || s.snapshot(p).Version != v.Version {
		return Binding{}, ErrDenied
	}
	return b, nil
}

// CheckRead must run before every mount, remount, handoff and proxy read.
// On failure the caller must withhold the mount and preserve local edits.
func (s *Service) CheckRead(ctx context.Context, claim Claim, id int64) error {
	_, err := s.authorize(ctx, claim, id, Read)
	return err
}

// Write reserves the effect before dispatch. All adapter failures are treated
// as indeterminate; no automatic retry is safe without reconciliation.
func (s *Service) Write(ctx context.Context, claim Claim, id int64, op Operation) error {
	if op != Push && op != CreatePR {
		return ErrDenied
	}
	b, err := s.authorize(ctx, claim, id, op)
	if err != nil {
		return err
	}
	if b.EffectID == "" {
		return ErrDenied
	}
	key := effect{claim.Workspace, claim.Task, b.EffectID}
	s.mu.Lock()
	if previous := s.writes[key]; previous != nil {
		s.mu.Unlock()
		return previous
	}
	s.writes[key] = ErrUncertain
	s.mu.Unlock()
	if err = s.github.Write(ctx, b, op); err != nil {
		return ErrUncertain
	}
	s.mu.Lock()
	s.writes[key] = ErrDuplicate
	s.mu.Unlock()
	return nil
}
