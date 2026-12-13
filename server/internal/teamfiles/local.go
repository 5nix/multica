package teamfiles

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"strings"
)

// NewLocal requires a dedicated, server-owned directory outside any upload
// handler or task mount. Only one service may own the directory at a time.
func NewLocal(dir string, auth Authorizer) (*Service, error) {
	if auth == nil || os.MkdirAll(dir, 0700) != nil {
		return nil, ErrStorage
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, ErrStorage
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, ErrStorage
	}
	s := &Service{root: root, auth: auth, files: make(map[string]record)}
	entries, err := os.ReadDir(dir)
	if err != nil {
		root.Close()
		return nil, ErrStorage
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".stage-") {
			continue
		}
		r, _, err := s.load(entry.Name(), false)
		if err != nil {
			root.Close()
			return nil, err
		}
		s.files[r.ID] = r
	}
	return s, nil
}

func (s *Service) Close() error {
	if s.root.Close() != nil {
		return ErrStorage
	}
	return nil
}

// A single rename publishes both the scope and the bytes. Reopening only
// scans the bounded JSON header of each object.
const headerLimit = 16 << 10

func (s *Service) save(r record, data []byte) (File, error) {
	header, err := json.Marshal(r)
	if err != nil || len(header) >= headerLimit {
		return File{}, ErrStorage
	}
	tmp := ".stage-" + rand.Text()
	f, err := s.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return File{}, ErrStorage
	}
	defer s.root.Remove(tmp)
	if _, err = f.Write(append(header, '\n')); err == nil {
		_, err = f.Write(data)
	}
	if f.Close() != nil || err != nil || s.root.Rename(tmp, r.ID) != nil {
		return File{}, ErrStorage
	}
	s.files[r.ID] = r
	return r.File, nil
}

func (s *Service) load(id string, body bool) (record, []byte, error) {
	info, err := s.root.Lstat(id)
	if err != nil || !info.Mode().IsRegular() {
		return record{}, nil, ErrStorage
	}
	f, err := s.root.Open(id)
	if err != nil {
		return record{}, nil, ErrStorage
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, headerLimit)
	line, err := reader.ReadSlice('\n')
	var r record
	if err != nil || json.Unmarshal(line, &r) != nil || r.ID != id || r.Revision == "" || r.Size != info.Size()-int64(len(line)) {
		return record{}, nil, ErrStorage
	}
	if !body {
		return r, nil, nil
	}
	data, err := io.ReadAll(reader)
	if err != nil || int64(len(data)) != r.Size {
		return record{}, nil, ErrStorage
	}
	return r, data, nil
}

func (s *Service) read(want record) ([]byte, error) {
	r, data, err := s.load(want.ID, true)
	if err != nil || r != want {
		return nil, ErrStorage
	}
	return data, nil
}
