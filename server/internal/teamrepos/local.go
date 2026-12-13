package teamrepos

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"strings"
	"unicode/utf8"
)

const (
	lockName  = "policies.lock"
	stateName = "policies.json"
	tempName  = "policies.tmp"
)

type localStore struct {
	root *os.Root
}

type record struct {
	Principal
	Policy
}

type snapshotFile struct {
	Records json.RawMessage
	Digest  [sha256.Size]byte
}

// NewLocal owns a dedicated private directory until Close. An unclean exit
// leaves a lock file. Remove it only after verifying the owner has stopped.
func NewLocal(identity Identity, github GitHub, dir string) (*Service, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("missing repository policy directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("repository policy directory must be private")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	lock, err := root.OpenFile(lockName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		root.Close()
		return nil, err
	}
	s := New(identity, github)
	s.local = &localStore{root}
	if err := lock.Close(); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	// A temporary file is never a committed snapshot.
	if info, err := root.Lstat(tempName); err == nil {
		if !info.Mode().IsRegular() {
			return nil, errors.Join(errInvalidState, s.Close())
		}
		if err := root.Remove(tempName); err != nil {
			return nil, errors.Join(err, s.Close())
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(err, s.Close())
	}
	if err := s.local.load(s.policies, s.writes); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

// Close invalidates outstanding changes before releasing directory ownership.
func (s *Service) Close() error {
	if s.local == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		clear(s.changes)
		s.mu.Unlock()
		// Keep the directory and policies until all dispatched writes settle.
		s.inFlight.Wait()
		s.mu.Lock()
		defer s.mu.Unlock()
		clear(s.policies)
		clear(s.writes)
		s.closeErr = errors.Join(s.local.root.Remove(lockName), s.local.root.Close())
	})
	return s.closeErr
}

func (r record) valid() bool {
	if r.Workspace == "" || !utf8.ValidString(r.Workspace) || !utf8.ValidString(r.User) ||
		!validID(r.AccountID) || !validID(r.InstallationID) || r.Version == 0 ||
		!(r.Source == Personal && r.User != "" || r.Source == Organization && r.User == "") {
		return false
	}
	for n, id := range r.Selected {
		if !validID(id) || n > 0 && id <= r.Selected[n-1] {
			return false
		}
	}
	return true
}

var errInvalidState = errors.New("invalid repository policy storage")

func (l *localStore) load(policies map[Principal]Policy, writes map[effect]error) error {
	info, err := l.root.Lstat(stateName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		return errInvalidState
	}
	raw, err := l.root.ReadFile(stateName)
	if err != nil {
		return err
	}
	var state snapshotFile
	if json.Unmarshal(raw, &state) != nil || sha256.Sum256(state.Records) != state.Digest {
		return errInvalidState
	}
	var data localData
	// The original payload was a bare array of policies.
	if len(state.Records) > 0 && state.Records[0] == '[' {
		if json.Unmarshal(state.Records, &data.Policies) != nil {
			return errInvalidState
		}
	} else {
		if json.Unmarshal(state.Records, &data) != nil || data.Effects == nil {
			return errInvalidState
		}
		encoded, err := json.Marshal(data)
		if err != nil || !bytes.Equal(encoded, state.Records) {
			return errInvalidState
		}
		if err := data.restore(writes); err != nil {
			return err
		}
	}
	if len(data.Policies) == 0 {
		return errInvalidState
	}
	canonical, err := json.Marshal(state)
	if err != nil || !bytes.Equal(bytes.TrimSpace(raw), canonical) {
		return errInvalidState
	}
	for _, r := range data.Policies {
		if !r.valid() || policies[r.Principal].Version != 0 {
			return errInvalidState
		}
		policies[r.Principal] = r.Policy
	}
	return nil
}

// save runs under Service.mu. A nil update persists an effect transition.
func (s *Service) save(update *record) error {
	l := s.local
	state := localData{Effects: make(map[effect]string, len(s.writes))}
	if update != nil {
		if !update.valid() {
			return errInvalidState
		}
		state.Policies = append(state.Policies, *update)
	}
	for key, v := range s.policies {
		if update == nil || key != update.Principal {
			state.Policies = append(state.Policies, record{key, v})
		}
	}
	for key, result := range s.writes {
		if result == ErrDuplicate {
			state.Effects[key] = "completed"
		} else {
			state.Effects[key] = "reserved"
		}
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	f, err := l.root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer l.root.Remove(tempName)
	err = json.NewEncoder(f).Encode(snapshotFile{data, sha256.Sum256(data)})
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := l.root.Rename(tempName, stateName); err != nil {
		return err
	}
	// A reservation must survive a crash before dispatch. Policy updates
	// retain their original rename commit point.
	dir, err := l.root.Open(".")
	if err == nil {
		err = errors.Join(dir.Sync(), dir.Close())
	}
	if update == nil {
		return err
	}
	return nil
}
