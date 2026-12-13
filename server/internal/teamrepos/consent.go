package teamrepos

import (
	"context"
	"slices"
)

// ReadScope is a point-in-time constraint on a personal user's consent.
// It cannot authorize a task or be used as a provider credential.
type ReadScope struct {
	service        *Service
	principal      Principal
	repository     int64
	grant, version uint64
}

func (s *Service) PersonalReadScope(ctx context.Context, scope Scope, id int64) (ReadScope, error) {
	if scope.Source != Personal || !validID(id) {
		return ReadScope{}, ErrDenied
	}
	p, _, err := s.principal(ctx, scope, true)
	if err != nil {
		return ReadScope{}, err
	}
	gen, ok := s.grant(p)
	if !ok {
		return ReadScope{}, ErrDenied
	}
	policy := s.snapshot(p)
	if !policy.All && !slices.Contains(policy.Selected, id) {
		return ReadScope{}, ErrDenied
	}
	return ReadScope{s, p, id, gen, policy.Version}, nil
}

// VerifyReadScope contacts the provider only when adding consent. Withdrawing
// a local grant must remain possible during an upstream outage.
func (s *Service) VerifyReadScope(ctx context.Context, read ReadScope) error {
	p := read.principal
	if !s.CurrentReadScope(read, p.User, p.Scope, read.repository) {
		return ErrDenied
	}
	inst, err := s.installation(ctx, p)
	if err != nil {
		return err
	}
	if s.snapshot(p).All && !inst.All {
		return ErrDenied
	}
	if err = s.check(ctx, p, read.repository, Read); err != nil {
		return err
	}
	again, _, err := s.principal(ctx, p.Scope, true)
	if err != nil || again != p || !s.CurrentReadScope(read, p.User, p.Scope, read.repository) {
		return ErrDenied
	}
	return nil
}

func (s *Service) CurrentReadScope(r ReadScope, user string, scope Scope, id int64) bool {
	if r.service != s || r.principal.User != user || r.principal.Scope != scope || r.repository != id || scope.Source != Personal {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.grants[r.principal] == (grantGeneration{version: r.grant}) && s.policies[r.principal].Version == r.version
}

func (r ReadScope) Revisions() (uint64, uint64) { return r.grant, r.version }
