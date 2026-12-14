package teamfiles

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"io"
	"math"
	"os"
	"regexp"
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
	d, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, ErrStorage
	}
	s := &Service{root: root, dir: d, auth: auth, files: make(map[string]*object)}
	actual, err := d.Stat()
	if err != nil || !os.SameFile(info, actual) || !lockDirectory(d) {
		s.Close()
		return nil, ErrStorage
	}
	entries, err := d.ReadDir(-1)
	if err != nil {
		s.Close()
		return nil, ErrStorage
	}
	for _, entry := range entries {
		id := entry.Name()
		if strings.HasPrefix(id, ".stage-") {
			if s.isStage(id) {
				if err := root.Remove(id); err != nil {
					s.Close()
					return nil, ErrStorage
				}
			}
			continue
		}
		if !objectName.MatchString(id) {
			continue
		}
		f, _, r, err := s.load(id)
		if err != nil {
			continue
		}
		f.Close()
		s.files[id] = &object{record: r}
	}
	return s, nil
}

func (s *Service) Close() error {
	rootErr := s.root.Close()
	if s.dir.Close() != nil || rootErr != nil {
		return ErrStorage
	}
	return nil
}

func (s *Service) syncDir() error {
	if s.dir.Sync() != nil {
		return ErrStorage
	}
	return nil
}

const headerLimit = 16 << 10
const stagePrefix = ".stage-teamfiles-"

var objectName = regexp.MustCompile(`^[A-Z2-7]{26,}$`)

// Older stages used a generic prefix. Only reclaim those with a recognizable
// object header. Never follow links or recursively remove a directory.
func (s *Service) isStage(name string) bool {
	info, err := s.root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return false
	}
	if token, ok := strings.CutPrefix(name, stagePrefix); ok {
		return objectName.MatchString(token)
	}
	if !objectName.MatchString(strings.TrimPrefix(name, ".stage-")) {
		return false
	}
	f, err := s.root.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	_, _, ok := readHeader(bufio.NewReaderSize(f, headerLimit))
	return ok
}

func readHeader(reader *bufio.Reader) (record, int64, bool) {
	line, err := reader.ReadSlice('\n')
	var r record
	if err != nil || json.Unmarshal(line, &r) != nil {
		return record{}, 0, false
	}
	valid := objectName.MatchString(r.ID) && objectName.MatchString(r.Revision) &&
		r.Workspace != "" && r.Owner != "" && r.Size >= 0 && validName(r.Name) && r.Scope.valid()
	return r, int64(len(line)), valid
}

func copyExact(dst io.Writer, src io.Reader, size int64) error {
	// Include one byte past the expected end to catch excess input and
	// preserve errors returned alongside the last chunk.
	if size == math.MaxInt64 {
		return ErrInvalid
	}
	n, err := io.Copy(dst, io.LimitReader(src, size+1))
	if err != nil {
		return err
	}
	if n != size {
		return ErrInvalid
	}
	return nil
}

// A single rename publishes both the scope and the bytes.
func (s *Service) save(r record, src io.Reader, authorize func() bool) (File, error) {
	header, err := json.Marshal(r)
	if err != nil || len(header) >= headerLimit {
		return File{}, ErrStorage
	}
	tmp := stagePrefix + rand.Text()
	f, err := s.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return File{}, ErrStorage
	}
	defer s.root.Remove(tmp)
	if _, err = f.Write(append(header, '\n')); err == nil {
		err = copyExact(f, src, r.Size)
	}
	if err == nil {
		err = f.Sync()
	}
	if f.Close() != nil || err != nil {
		if err == ErrInvalid {
			return File{}, err
		}
		return File{}, ErrStorage
	}
	if !authorize() {
		return File{}, ErrDenied
	}
	if s.root.Rename(tmp, r.ID) != nil {
		return File{}, ErrStorage
	}
	s.mu.Lock()
	s.files[r.ID] = &object{record: r}
	s.mu.Unlock()
	if err := s.syncDir(); err != nil {
		return File{}, err
	}
	return r.file(true), nil
}

func (s *Service) load(id string) (*os.File, io.Reader, record, error) {
	info, err := s.root.Lstat(id)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, nil, record{}, ErrStorage
	}
	f, err := s.root.Open(id)
	if err != nil {
		return nil, nil, record{}, ErrStorage
	}
	reader := bufio.NewReaderSize(f, headerLimit)
	r, offset, ok := readHeader(reader)
	if !ok || r.ID != id || r.Size != info.Size()-offset {
		f.Close()
		return nil, nil, record{}, ErrStorage
	}
	return f, reader, r, nil
}

func (s *Service) open(want record) (*os.File, io.Reader, error) {
	f, src, r, err := s.load(want.ID)
	if err != nil {
		return nil, nil, err
	}
	if r != want {
		f.Close()
		return nil, nil, ErrStorage
	}
	return f, src, nil
}

func (s *Service) read(want record) ([]byte, error) {
	f, src, err := s.open(want)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(src)
	if err != nil || int64(len(data)) != want.Size {
		return nil, ErrStorage
	}
	return data, nil
}
