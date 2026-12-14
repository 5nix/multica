package teamrepos

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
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
	dir  *os.File
}

type record struct {
	Principal
	Policy
}

type snapshotFile struct {
	Records json.RawMessage
	Digest  [sha256.Size]byte
}

// NewLocal owns a dedicated private directory until Close. Darwin and Linux
// recover their own locks on restart. Only remove an unrecognized policies.lock
// manually after verifying that every writer has stopped.
func NewLocal(identity Identity, github GitHub, dir string) (*Service, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("missing repository policy directory")
	}
	if trimmed := strings.TrimRight(dir, "/"); runtime.GOOS != "windows" && trimmed != "" {
		dir = trimmed
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("repository policy directory must be private")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	d, err := root.Open(".")
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	actual, err := d.Stat()
	if err == nil && (!os.SameFile(info, actual) || !owned(actual) || runtime.GOOS != "windows" && actual.Mode().Perm()&0077 != 0) {
		err = errInvalidState
	}
	if err == nil {
		err = acquireLock(root, d)
	}
	if err != nil {
		return nil, errors.Join(err, d.Close(), root.Close())
	}
	s := New(identity, github)
	s.local = &localStore{root: root, dir: d}
	// A temporary file is never a committed snapshot.
	if info, err := root.Lstat(tempName); err == nil {
		if !privateFile(info) {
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
		s.closeErr = errors.Join(releaseLock(s.local.root), s.local.root.Close(), s.local.dir.Close())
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

func privateFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && owned(info) && (runtime.GOOS == "windows" || info.Mode().Perm() == 0600)
}

func (l *localStore) load(policies map[Principal]Policy, writes map[effect]effectState) error {
	info, err := l.root.Lstat(stateName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !privateFile(info) {
		return errInvalidState
	}
	file, err := l.root.Open(stateName)
	if err != nil {
		return err
	}
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) || !privateFile(actual) {
		return errors.Join(errInvalidState, err, file.Close())
	}
	raw, err := io.ReadAll(file)
	err = errors.Join(err, file.Close())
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
		if result.status == ErrDuplicate {
			state.Effects[key] = "completed"
		} else {
			state.Effects[key] = "reserved"
		}
		if result.digest != "" {
			state.Effects[key] += ":" + result.digest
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
	err = l.dir.Sync()
	if update == nil {
		return err
	}
	return nil
}
