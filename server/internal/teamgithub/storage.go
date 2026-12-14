package teamgithub

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/multica-ai/multica/server/internal/teamrepos"
)

const maxRecord = 128 << 10

// Authenticate the complete binding without exposing account names on disk.
func filename(r teamrepos.GitHubRegistration) string {
	b, _ := json.Marshal(r)
	return fmt.Sprintf("teamgithub-v1-%x", sha256.Sum256(b))
}

func (rec record) name() string {
	if rec.File != "" {
		return rec.File
	}
	return filename(rec.Registration)
}

func (s *Service) load(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || os.MkdirAll(path, 0700) != nil {
		return ErrStorage
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || !owned(info) {
		return ErrStorage
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return ErrStorage
	}
	dir, err := root.Open(".")
	if err != nil {
		root.Close()
		return ErrStorage
	}
	s.dir = dir
	s.root = root
	actual, err := dir.Stat()
	if err != nil || !os.SameFile(info, actual) || !lock(dir) {
		s.Close()
		return ErrStorage
	}
	files, err := dir.ReadDir(-1)
	if err != nil {
		s.Close()
		return ErrStorage
	}
	for _, f := range files {
		name := f.Name()
		if strings.HasPrefix(name, ".stage-teamgithub-") {
			continue
		}
		var rec record
		if !s.read(name, &rec) {
			s.Close()
			return ErrStorage
		}
		r := rec.Registration
		if _, err := teamrepos.NewGitHubCatalog([]teamrepos.GitHubRegistration{r}, s, s.http.Transport); err != nil {
			s.Close()
			return ErrStorage
		}
		if !rec.Quarantined {
			if current, ok := s.bindings[r.InstallationID]; ok {
				r.Account = current.Account
				if r == current {
					rec.File = name
					rec.Registration = current
				}
			}
			if _, err := s.catalog(rec.Registration, s); err != nil || !s.allowed(rec.Registration) {
				// Permanently disable removed identities before serving the new directory.
				rec.Quarantined = true
				rec.Interrupted = true
				rec.Refresh = ""
				if err := s.save(rec); err != nil {
					s.Close()
					return err
				}
			}
		}
		if rec.Quarantined {
			s.retired[name] = &entry{record: rec}
			continue
		}
		if s.entries[r.InstallationID] != nil {
			s.Close()
			return ErrStorage
		}
		s.entries[r.InstallationID] = &entry{record: rec}
	}
	return nil
}

func (s *Service) read(name string, rec *record) bool {
	info, err := s.root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !owned(info) || info.Size() > maxRecord {
		return false
	}
	f, err := s.root.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil || len(data) > maxRecord {
		return false
	}
	plain, err := s.box.OpenWithAAD(data, []byte(name))
	return err == nil && json.Unmarshal(plain, rec) == nil && rec.name() == name
}

func (s *Service) save(rec record) error {
	name := rec.name()
	plain, err := json.Marshal(rec)
	if err != nil {
		return ErrStorage
	}
	data, err := s.box.SealWithAAD(plain, []byte(name))
	if err != nil || len(data) > maxRecord {
		return ErrStorage
	}
	tmp := ".stage-teamgithub-" + rand.Text()
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ErrStorage
	}
	defer s.root.Remove(tmp)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if f.Close() != nil || err != nil || s.root.Rename(tmp, name) != nil || s.dir.Sync() != nil {
		return ErrStorage
	}
	return nil
}

func (s *Service) remove(name string) error {
	if err := s.root.Remove(name); err != nil && !os.IsNotExist(err) {
		return ErrStorage
	}
	if s.dir.Sync() != nil {
		return ErrStorage
	}
	return nil
}

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root == nil {
		return nil
	}
	clear(s.retired)
	clear(s.entries)
	err := s.root.Close()
	s.root = nil
	if s.dir.Close() != nil || err != nil {
		return ErrStorage
	}
	return nil
}
