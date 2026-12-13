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
	Workspace, Task, Project, Chat, Agent, Runtime string
	Generation                                     uint64
}

// Binding is supplied only by Identity. Initiator is the current membership of
// the original requester. RootTaskID is the original request verified from
// the retry chain, never an ID supplied by a worker. EffectID identifies one
// write within that request. Independent manual runs have their own root.
type Binding struct {
	Claim
	Scope                                 Scope
	Initiator                             Actor
	RepositoryID                          int64
	Operation                             Operation
	PersonalConsent, OrganizationApproved bool
	RootTaskID, EffectID                  string
	// ApprovedWrite is the exact publication digest from trusted approval
	// storage. Never derive it from an incoming worker request.
	ApprovedWrite string
}

type authorization struct {
	Binding
	principal      Principal
	grant, version uint64
	all            bool
}

func (s *Service) resolveAuthorization(ctx context.Context, claim Claim, id int64, op Operation) (authorization, error) {
	if claim.Workspace == "" || claim.Task == "" || (claim.Project == "") == (claim.Chat == "") || claim.Agent == "" || claim.Runtime == "" || claim.Generation == 0 || id <= 0 {
		return authorization{}, ErrDenied
	}
	b, err := s.identity.Resolve(ctx, claim, op)
	if err != nil {
		return authorization{}, err
	}
	if claim.Chat != "" && (op != Read || b.Scope.Source != Personal) {
		return authorization{}, ErrDenied
	}
	if b.Claim != claim || b.Scope.Workspace != claim.Workspace || b.RepositoryID != id || b.Operation != op {
		return authorization{}, ErrDenied
	}
	p, _, err := principalFor(b.Scope, b.Initiator, false)
	if err != nil || (p.Source == Personal && !b.PersonalConsent) || (p.Source == Organization && !b.OrganizationApproved) {
		return authorization{}, ErrDenied
	}
	gen, ok := s.grant(p)
	if !ok {
		return authorization{}, ErrDenied
	}
	v := s.snapshot(p)
	if !v.All && !slices.Contains(v.Selected, id) {
		return authorization{}, ErrDenied
	}
	return authorization{Binding: b, principal: p, grant: gen, version: v.Version, all: v.All}, nil
}

func (s *Service) confirm(ctx context.Context, a authorization) error {
	current, err := s.identity.Resolve(ctx, a.Claim, a.Operation)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if current != a.Binding || s.closed || s.policies[a.principal].Version != a.version || s.grants[a.principal] != (grantGeneration{version: a.grant}) {
		return ErrDenied
	}
	return ctx.Err()
}

func (s *Service) authorize(ctx context.Context, claim Claim, id int64, op Operation) (authorization, error) {
	a, err := s.resolveAuthorization(ctx, claim, id, op)
	if err != nil {
		return authorization{}, err
	}
	if err = s.checkGrant(ctx, a); err != nil {
		return authorization{}, err
	}
	return a, nil
}

func (s *Service) checkGrant(ctx context.Context, a authorization) error {
	installation, err := s.installation(ctx, a.principal)
	if err != nil {
		return err
	}
	if a.all && !installation.All {
		return ErrDenied
	}
	if err = s.check(ctx, a.principal, a.RepositoryID, a.Operation); err != nil {
		return err
	}
	return s.confirm(ctx, a)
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
	if b.RootTaskID == "" || b.EffectID == "" || b.ApprovedWrite != "" {
		return ErrDenied
	}
	key := effectKey(claim.Workspace, b.RootTaskID, b.EffectID)
	if err := s.reserve(key, b); err != nil {
		return err
	}
	defer s.inFlight.Done()
	// A durable reservation can block on storage. Recheck the exact attempt,
	// membership and policy after it completes, before dispatching anything.
	if err = s.confirm(ctx, b); err != nil {
		return s.abortUndispatched(key, err)
	}
	// The installation may also have narrowed while we synced the
	// reservation. Check the original principal and operation again.
	if err = s.checkGrant(ctx, b); err != nil {
		return s.abortUndispatched(key, err)
	}
	if err = s.github.Write(ctx, b.Binding, op); err != nil {
		return ErrUncertain
	}
	return s.complete(key)
}
