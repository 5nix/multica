package teamgithub

import (
	"context"
	"crypto/rand"
	"sort"
	"time"

	"github.com/multica-ai/multica/server/internal/teamrepos"
)

func (s *Service) allowed(r teamrepos.GitHubRegistration) bool {
	current, ok := s.bindings[r.InstallationID]
	return s.bindings == nil || ok && current == r
}

// Caller holds mu. A fresh exchange cannot transfer an existing token
// between principals or turn a pending revocation into a live credential.
func (s *Service) protected(r teamrepos.GitHubRegistration, access string) bool {
	if access == "" {
		return false
	}
	if s.revoking[access] {
		return true
	}
	for _, e := range s.retired {
		if e.Access == access {
			return true
		}
	}
	for _, e := range s.entries {
		if e.Access == access && (e.Registration != r || e.Revoking) {
			return true
		}
	}
	return false
}

// Quarantined returns opaque handles for trusted, local operator use only.
// Never expose these or RevokeQuarantined through a user-facing endpoint.
func (s *Service) Quarantined() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id := range s.retired {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// RevokeQuarantined retries one explicit deletion with the original app.
// Keep the encrypted record until the provider confirms revocation.
func (s *Service) RevokeQuarantined(ctx context.Context, id string) error {
	s.mu.Lock()
	e := s.retired[id]
	if s.root == nil || id == "" {
		s.mu.Unlock()
		return teamrepos.ErrDenied
	}
	if e == nil {
		s.mu.Unlock()
		return nil
	}
	if e.busy != nil || e.Access != "" && (e.Registration.Source != teamrepos.Personal || e.Registration.AppID != s.personalID) {
		s.mu.Unlock()
		return ErrRevocation
	}
	e.busy = make(chan struct{})
	s.mu.Unlock()
	err := s.revokeUnused(ctx, e.Access)
	s.mu.Lock()
	defer s.mu.Unlock()
	close(e.busy)
	e.busy = nil
	if err != nil {
		return err
	}
	e.Access = ""
	if s.root == nil || s.save(e.record) != nil || s.remove(id) != nil {
		return ErrStorage
	}
	delete(s.retired, id)
	return nil
}

// A rejected exchange can return a token identical to an existing grant.
// Reserve the token across the network call so no concurrent exchange adopts it.
func (s *Service) revokeUnused(ctx context.Context, access string) error {
	if access == "" {
		return nil
	}
	s.mu.Lock()
	if s.revoking[access] {
		s.mu.Unlock()
		return ErrRevocation
	}
	for _, e := range s.entries {
		if e.Access == access && !e.Revoking {
			s.mu.Unlock()
			return teamrepos.ErrDenied
		}
	}
	s.revoking[access] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.revoking, access); s.mu.Unlock() }()
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return s.revoke(cleanup, access)
}

func (s *Service) discard(ctx context.Context, r teamrepos.GitHubRegistration, access string) error {
	if s.revokeUnused(ctx, access) != ErrRevocation {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := record{Registration: r, Access: access, File: "teamgithub-v2-" + rand.Text(), Quarantined: true}
	if s.root != nil && s.save(rec) == nil {
		s.retired[rec.name()] = &entry{record: rec}
	}
	return ErrRevocation
}

// Disconnect persists denial before any remote side effect. A retry can
// continue after a crash, a timeout, or an unsuccessful file removal.
func (s *Service) Disconnect(ctx context.Context, r teamrepos.GitHubRegistration) error {
	s.mu.Lock()
	e := s.entries[r.InstallationID]
	if s.root == nil || !s.allowed(r) || e != nil && e.Registration != r {
		s.mu.Unlock()
		return teamrepos.ErrDenied
	}
	if e == nil {
		s.mu.Unlock()
		return nil
	}
	if e.removing {
		s.mu.Unlock()
		return ErrRevocation
	}
	e.Revoking = true
	e.Interrupted = true
	e.Refresh = ""
	if err := s.save(e.record); err != nil {
		s.mu.Unlock()
		return err
	}
	e.removing = true
	done := e.busy
	s.mu.Unlock()
	defer func() { s.mu.Lock(); e.removing = false; s.mu.Unlock() }()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ErrRevocation
		case <-time.After(15 * time.Second):
			return ErrRevocation
		}
	}
	s.mu.Lock()
	access := e.Access
	pending := e.cleanupErr
	s.mu.Unlock()
	if err := s.revokeUnused(ctx, access); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil {
		return ErrStorage
	}
	e.Access = ""
	if err := s.save(e.record); err != nil {
		return err
	}
	if err := s.remove(e.name()); err != nil {
		return err
	}
	delete(s.entries, r.InstallationID)
	return pending
}
