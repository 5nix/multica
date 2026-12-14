//go:build darwin || linux

package teamexec

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// ResourceAccess belongs to one already authenticated attempt. CheckAccess
// must reject a stale generation, completion or loss of authority. Each read
// must independently verify current consent for the exact resource.
type ResourceAccess interface {
	CheckAccess(context.Context) error
	ReadFile(context.Context, string) ([]byte, error)
	ReadRepositoryFile(context.Context, int64, int64, string, string) ([]byte, error)
}

type RepositoryFile struct {
	Installation, Repository int64
	Commit, Path             string
}

// Selection pins one or both inputs. Their combined content is limited to 1 MiB.
type Selection struct {
	FileID     string
	Repository *RepositoryFile
}

type SyntheticRun struct {
	executable string
	access     ResourceAccess
	aliases    string
	selection  Selection
	started    *atomic.Bool
}

// NewSyntheticRun is for the trusted isolated-worker fixture only. The caller
// controls the executable through launch and owns exclusive admission and
// teardown of the underlying attempt. Never accept a program from a task.
func NewSyntheticRun(executable string, access ResourceAccess, selection Selection) (*SyntheticRun, error) {
	if access == nil {
		return nil, denied
	}
	run, err := prepareResourceRun(executable, selection)
	if err != nil {
		return nil, err
	}
	run.access = access
	return run, nil
}

// Bind the access handle only after the trusted supervisor is admitted.
func prepareResourceRun(executable string, selection Selection) (*SyntheticRun, error) {
	if !filepath.IsAbs(executable) || (selection.FileID == "" && selection.Repository == nil) {
		return nil, denied
	}
	aliases := ""
	if selection.FileID != "" {
		if !validLabel(selection.FileID) {
			return nil, denied
		}
		aliases += "a"
	}
	if selection.Repository != nil {
		r := *selection.Repository
		if r.Installation <= 0 || r.Repository <= 0 || len(r.Commit) != 40 || strings.ToLower(r.Commit) != r.Commit ||
			r.Commit == strings.Repeat("0", 40) || !fs.ValidPath(r.Path) || r.Path == "." || strings.ContainsAny(r.Path, "\\\x00") {
			return nil, denied
		}
		if _, err := hex.DecodeString(r.Commit); err != nil {
			return nil, denied
		}
		selection.Repository = &r
		aliases += "b"
	}
	return &SyntheticRun{executable: executable, aliases: aliases, selection: selection, started: new(atomic.Bool)}, nil
}

func (r *SyntheticRun) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := r.access.CheckAccess(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return denied
	}
	return nil
}

// Run consumes this handle even when startup or delivery fails.
func (r *SyntheticRun) Run(parent context.Context) error {
	if r == nil || r.started == nil || r.started.Swap(true) {
		return denied
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	if err := r.check(ctx); err != nil {
		return err
	}
	cmd, err := isolatedCommand(ctx, r.executable, "resource-"+r.aliases)
	if err != nil {
		return denied
	}
	for _, f := range cmd.ExtraFiles {
		defer f.Close()
	}
	if err := exchange(ctx, cancel, cmd, r.serveResources); err != nil {
		if parent.Err() != nil {
			return parent.Err()
		}
		return denied
	}
	return r.check(ctx)
}

// Only the two fixed aliases have a wire representation. This pipe has no
// connection to the broker's writable tools. Require a receipt for each
// binary frame before accepting the next request or completion.
func (r *SyntheticRun) serveResources(ctx context.Context, in io.Reader, out io.Writer) error {
	remaining := maxPipeBytes
	for _, alias := range []byte(r.aliases) {
		var request [2]byte
		if _, err := io.ReadFull(in, request[:]); err != nil || request != [2]byte{alias, '\n'} {
			return errToolProtocol
		}
		if err := r.check(ctx); err != nil {
			return err
		}
		var data []byte
		var err error
		if alias == 'a' {
			data, err = r.access.ReadFile(ctx, r.selection.FileID)
		} else {
			f := r.selection.Repository
			data, err = r.access.ReadRepositoryFile(ctx, f.Installation, f.Repository, f.Commit, f.Path)
		}
		if err != nil || len(data) > remaining {
			return denied
		}
		remaining -= len(data)
		sum := sha256.Sum256(data)
		if err := r.check(ctx); err != nil {
			return err
		}
		if err := binary.Write(out, binary.BigEndian, uint32(len(data))); err != nil {
			return err
		}
		if n, err := out.Write(data); err != nil || n != len(data) {
			return errToolProtocol
		}
		var receipt [sha256.Size]byte
		if _, err := io.ReadFull(in, receipt[:]); err != nil || receipt != sum {
			return errToolProtocol
		}
	}
	var done [len(toolCompletion)]byte
	if _, err := io.ReadFull(in, done[:]); err != nil || string(done[:]) != toolCompletion {
		return errToolProtocol
	}
	var extra [1]byte
	if _, err := io.ReadFull(in, extra[:]); err != io.EOF {
		return errToolProtocol
	}
	return r.check(ctx)
}
