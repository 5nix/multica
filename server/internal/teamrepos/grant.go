package teamrepos

// An in-process generation fences in-flight responses and pending settings.
// Durable credentials are checked separately on every provider request.
type grantGeneration struct {
	version  uint64
	changing bool
}

func (s *Service) grant(p Principal) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.grants[p]
	return g.version, !s.closed && !g.changing
}

func (s *Service) currentGrant(p Principal, version uint64) bool {
	current, ok := s.grant(p)
	return ok && current == version
}

// ChangeGrant invalidates pending changes even when a token exchange or
// revocation returns an uncertain outcome. No provider call holds s.mu.
func (s *Service) ChangeGrant(p Principal, change func() error) error {
	s.mu.Lock()
	g := s.grants[p]
	if s.closed || g.changing {
		s.mu.Unlock()
		return ErrDenied
	}
	delete(s.changes, p)
	g.version++
	g.changing = true
	s.grants[p] = g
	s.inFlight.Add(1)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		g.changing = false
		s.grants[p] = g
		s.mu.Unlock()
		s.inFlight.Done()
	}()
	return change()
}
