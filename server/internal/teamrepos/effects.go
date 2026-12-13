package teamrepos

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"
)

type effect string

type effectState struct {
	status error
	digest string
}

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

func (data localData) restore(writes map[effect]effectState) error {
	for key, status := range data.Effects {
		raw, err := hex.DecodeString(string(key))
		if err != nil || len(raw) != sha256.Size || hex.EncodeToString(raw) != string(key) {
			return errInvalidState
		}
		status, digest, bound := strings.Cut(status, ":")
		if bound {
			raw, err := hex.DecodeString(digest)
			if err != nil || len(raw) != sha256.Size || hex.EncodeToString(raw) != digest {
				return errInvalidState
			}
		}
		switch status {
		case "reserved":
			writes[key] = effectState{ErrUncertain, digest}
		case "completed":
			writes[key] = effectState{ErrDuplicate, digest}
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
	if previous, exists := s.writes[key]; exists {
		if previous.digest != a.ApprovedWrite {
			return ErrDenied
		}
		return previous.status
	}
	s.writes[key] = effectState{ErrUncertain, a.ApprovedWrite}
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
	previous := s.writes[key]
	delete(s.writes, key)
	if s.local != nil {
		if err := s.save(nil); err != nil {
			s.writes[key] = previous
			return ErrUncertain
		}
	}
	return cause
}

func (s *Service) complete(key effect) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.writes[key]
	s.writes[key] = effectState{ErrDuplicate, previous.digest}
	if s.local != nil {
		if err := s.save(nil); err != nil {
			s.writes[key] = previous
			return ErrUncertain
		}
	}
	return nil
}
