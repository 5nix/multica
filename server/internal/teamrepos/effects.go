package teamrepos

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

type effect string

type localData struct {
	Policies []record
	Effects  map[effect]string
}

// Length prefixes keep arbitrary IDs distinct without storing the binding.
func effectKey(workspace, task, id string) effect {
	h := sha256.New()
	for _, part := range []string{workspace, task, id} {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		h.Write([]byte(part))
	}
	return effect(hex.EncodeToString(h.Sum(nil)))
}

func (data localData) restore(writes map[effect]error) error {
	for key, status := range data.Effects {
		raw, err := hex.DecodeString(string(key))
		if err != nil || len(raw) != sha256.Size || hex.EncodeToString(raw) != string(key) {
			return errInvalidState
		}
		switch status {
		case "reserved":
			writes[key] = ErrUncertain
		case "completed":
			writes[key] = ErrDuplicate
		default:
			return errInvalidState
		}
	}
	return nil
}

func (s *Service) reserve(key effect, a authorization) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.grants[a.principal] != (grantGeneration{version: a.grant}) || s.policies[a.principal].Version != a.version {
		return ErrDenied
	}
	if previous := s.writes[key]; previous != nil {
		return previous
	}
	s.writes[key] = ErrUncertain
	if s.local != nil {
		if err := s.save(nil); err != nil {
			// The rename may already have succeeded. Keep the reservation.
			return ErrUncertain
		}
	}
	s.inFlight.Add(1)
	return nil
}

// Only the holder of a fresh reservation may release it, and only before
// entering the adapter. Once dispatched an error is always indeterminate.
func (s *Service) abortUndispatched(key effect, cause error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.writes, key)
	if s.local != nil {
		if err := s.save(nil); err != nil {
			s.writes[key] = ErrUncertain
			return ErrUncertain
		}
	}
	return cause
}

func (s *Service) complete(key effect) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes[key] = ErrDuplicate
	if s.local != nil {
		if err := s.save(nil); err != nil {
			s.writes[key] = ErrUncertain
			return ErrUncertain
		}
	}
	return nil
}
