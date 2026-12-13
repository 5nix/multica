//go:build darwin || linux

package teamexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type syntheticAccess struct {
	file       string
	repo       RepositoryFile
	data       []byte
	duringRead func(context.Context)
	readErr    error
	revoked    bool
}

func (s *syntheticAccess) CheckAccess(context.Context) error {
	if s.revoked {
		return errors.New("private refusal details")
	}
	return nil
}

func (s *syntheticAccess) ReadFile(ctx context.Context, id string) ([]byte, error) {
	if s.file != "" {
		return nil, denied
	}
	s.file = id
	if s.duringRead != nil {
		s.duringRead(ctx)
	}
	return s.data, s.readErr
}

func (s *syntheticAccess) ReadRepositoryFile(_ context.Context, installation, repository int64, commit, path string) ([]byte, error) {
	if s.repo != (RepositoryFile{}) {
		return nil, denied
	}
	s.repo = RepositoryFile{installation, repository, commit, path}
	return []byte("\xff\x00blob\n"), nil
}

func TestSyntheticRun(t *testing.T) {
	exe := buildIsolatedWorker(t, "./testdata/isolated-worker")
	if runtime.GOOS == "linux" {
		for _, helper := range []string{"/usr/bin/bwrap", "/usr/bin/prlimit"} {
			if _, err := os.Stat(helper); errors.Is(err, fs.ErrNotExist) {
				s := &syntheticAccess{}
				run, err := NewSyntheticRun(exe, s, Selection{FileID: "chosen"})
				check(t, err)
				reject(t, run.Run(t.Context()))
				if s.file != "" {
					t.Fatal("read without isolation")
				}
				t.Skipf("verified refusal without %s", helper)
			}
		}
	}
	t.Setenv("SYNTHETIC_MARKER", "private")
	pinned := RepositoryFile{41, 52, strings.Repeat("a", 40), "private/source"}
	for _, tc := range []struct {
		name, file string
		repo       bool
	}{
		{"file", "chosen", false}, {"repository", "", true}, {"both", "chosen", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &syntheticAccess{data: bytes.Repeat([]byte{0xff, 0, 10}, 50000)}
			selection := Selection{FileID: tc.file}
			var want RepositoryFile
			if tc.repo {
				selected := pinned
				selection.Repository = &selected
				want = pinned
			}
			run, err := NewSyntheticRun(exe, s, selection)
			check(t, err)
			if tc.repo {
				selection.Repository.Path = "changed"
			}
			duplicate := *run
			check(t, run.Run(t.Context()))
			reject(t, duplicate.Run(t.Context()))
			if s.file != tc.file || s.repo != want {
				t.Fatal("wrong resource selection")
			}
		})
	}
	t.Run("generation expires during read", func(t *testing.T) {
		s := &syntheticAccess{data: []byte("private")}
		s.duringRead = func(context.Context) { s.revoked = true }
		run, err := NewSyntheticRun(exe, s, Selection{"chosen", &pinned})
		check(t, err)
		reject(t, run.Run(t.Context()))
		if s.file != "chosen" || s.repo != (RepositoryFile{}) {
			t.Fatal("read after revocation")
		}
		reject(t, run.Run(t.Context()))
	})
	t.Run("cancel and concurrent replay", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		started := make(chan struct{})
		s := &syntheticAccess{duringRead: func(ctx context.Context) { close(started); <-ctx.Done() }}
		run, err := NewSyntheticRun(exe, s, Selection{"chosen", &pinned})
		check(t, err)
		done := make(chan error, 1)
		go func() { done <- run.Run(ctx) }()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("worker did not request resource")
		}
		reject(t, run.Run(ctx))
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || s.repo != (RepositoryFile{}) {
			t.Fatalf("cancel: %v", err)
		}
	})
	t.Run("exit without receipt", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "main.go")
		check(t, os.WriteFile(src, []byte(`package main
import ("fmt"; "os"; "io")
func main(){ fmt.Println("a"); io.CopyN(io.Discard,os.Stdin,5) }`), 0600))
		s := &syntheticAccess{data: []byte("x")}
		run, err := NewSyntheticRun(buildIsolatedWorker(t, src), s, Selection{FileID: "chosen"})
		check(t, err)
		reject(t, run.Run(t.Context()))
		if s.file != "chosen" {
			t.Fatal("worker never read")
		}
		reject(t, run.Run(t.Context()))
	})
}

func TestResourcePipe(t *testing.T) {
	data := []byte("private")
	sum := sha256.Sum256(data)
	receipt := "a\n" + string(sum[:])
	for _, input := range []string{"b\n", "a/path\n", "../file\n", toolCompletion, "a\n", "a\n" + strings.Repeat("x", 32), receipt, receipt + "a\n", receipt + toolCompletion + "x"} {
		s := &syntheticAccess{data: data}
		run, err := NewSyntheticRun("/fixture", s, Selection{FileID: "chosen"})
		check(t, err)
		var out bytes.Buffer
		if run.serveResources(t.Context(), strings.NewReader(input), &out) == nil {
			t.Fatal("accepted invalid stream")
		}
		if !strings.HasPrefix(input, "a\n") && (s.file != "" || out.Len() != 0) {
			t.Fatal("invalid alias reached reader")
		}
	}
	for _, op := range []string{"install", "dependency", "write", "read", "cache", "history", "log"} {
		s := &syntheticAccess{data: data}
		run, err := NewSyntheticRun("/fixture", s, Selection{FileID: "chosen"})
		check(t, err)
		var out bytes.Buffer
		input := receipt + `{"op":"` + op + `","name":"sample","data":"private"}` + "\n" + toolCompletion
		if run.serveResources(t.Context(), strings.NewReader(input), &out) == nil || !bytes.Equal(out.Bytes(), append([]byte{0, 0, 0, 7}, data...)) {
			t.Fatalf("accepted %s", op)
		}
	}
	for _, mode := range []string{"before", "during", "oversize", "read error"} {
		s := &syntheticAccess{data: data, revoked: mode == "before"}
		if mode == "during" {
			s.duringRead = func(context.Context) { s.revoked = true }
		}
		if mode == "read error" {
			s.readErr = errors.New("private resource details")
		}
		if mode == "oversize" {
			s.data = make([]byte, maxPipeBytes+1)
		}
		run, err := NewSyntheticRun("/fixture", s, Selection{FileID: "chosen"})
		check(t, err)
		var out bytes.Buffer
		reject(t, run.serveResources(t.Context(), strings.NewReader(receipt+toolCompletion), &out))
		if out.Len() != 0 || (mode == "before" && s.file != "") {
			t.Fatalf("released data: %s", mode)
		}
	}
}

type revokeAtEOF struct {
	io.Reader
	access *syntheticAccess
}

func (r revokeAtEOF) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.access.revoked = true
	}
	return n, err
}

func TestResourceCompletionRechecksAccess(t *testing.T) {
	access := &syntheticAccess{}
	run, err := NewSyntheticRun("/fixture", access, Selection{FileID: "empty"})
	check(t, err)
	sum := sha256.Sum256(nil)
	in := revokeAtEOF{strings.NewReader("a\n" + string(sum[:]) + toolCompletion), access}
	var out bytes.Buffer
	reject(t, run.serveResources(t.Context(), in, &out))
	if !access.revoked || !bytes.Equal(out.Bytes(), []byte{0, 0, 0, 0}) {
		t.Fatal("did not reach completion")
	}
}

func TestInvalidSelection(t *testing.T) {
	for _, selection := range []Selection{{}, {Repository: &RepositoryFile{1, 2, "main", "src"}}, {Repository: &RepositoryFile{1, 2, strings.Repeat("1", 40), "../src"}}} {
		if run, err := NewSyntheticRun("/fixture", &syntheticAccess{}, selection); run != nil || err == nil {
			t.Fatal("accepted invalid selection")
		}
	}
}
