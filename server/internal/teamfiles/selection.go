package teamfiles

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"time"
)

const selectionLifetime = 24 * time.Hour

// The object lock serializes publication, handoff, reads and file mutations.
// Only digests and fencing information are stored alongside the object.
type selectionProof struct {
	Generation       uint64
	Expires          int64
	Content, Binding [sha256.Size]byte
}

func digest(v any) [sha256.Size]byte {
	data, _ := json.Marshal(v)
	return sha256.Sum256(data)
}

func selectionName(r record, task string) string {
	return fmt.Sprintf(".selection-%s-%x", r.ID, digest([3]string{r.Workspace, task, r.Revision}))
}

func (p selectionProof) binding(r record, a Attempt) [sha256.Size]byte {
	return digest(struct {
		File    record
		Attempt Attempt
		Expires int64
		Content [sha256.Size]byte
	}{r, a, p.Expires, p.Content})
}

func (s *Service) proof(name string) (selectionProof, error) {
	info, err := s.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return selectionProof{}, os.ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 1024 {
		return selectionProof{}, ErrDenied
	}
	f, err := s.root.Open(name)
	if err != nil {
		return selectionProof{}, ErrDenied
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	var p selectionProof
	if err != nil || json.Unmarshal(data, &p) != nil || p.Generation == 0 || p.Expires <= 0 {
		return selectionProof{}, ErrDenied
	}
	canonical, _ := json.Marshal(p)
	if !bytes.Equal(data, canonical) {
		return selectionProof{}, ErrDenied
	}
	return p, nil
}

func (p selectionProof) valid(r record, a Attempt) bool {
	return p.Generation == a.Generation && p.Binding == p.binding(r, a) && time.Now().UnixNano() < p.Expires
}

// Salt the digest with the random revision so identical inputs do not
// produce matching sidecar digests across files or scopes.
func contentHash(r record) hash.Hash {
	h := sha256.New()
	io.WriteString(h, r.Revision)
	return h
}

func (s *Service) contentDigest(r record) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, src, err := s.open(r)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := contentHash(r)
	n, err := io.Copy(h, src)
	if err != nil || n != r.Size {
		return sum, ErrStorage
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// Restore authenticates a reader for an existing selection. A newer generation
// alone never inherits a prior attempt's selection.
func (s *Service) Restore(ctx context.Context, ws, task, id string) (Selection, error) {
	o, err := s.lock(ws, id)
	if err != nil {
		return Selection{}, err
	}
	defer o.mu.Unlock()
	ref, err := s.resolve(ctx, ws, task, o.record, true)
	if err != nil {
		return Selection{}, err
	}
	if ref.attempt.livePersonal() {
		return Selection{}, ErrDenied
	}
	ref.proof, err = s.proof(selectionName(o.record, task))
	if err != nil || !ref.proof.valid(o.record, ref.attempt) {
		return Selection{}, ErrDenied
	}
	sum, err := s.contentDigest(o.record)
	if err != nil || sum != ref.proof.Content || !s.checkReader(ctx, o.record, ref) {
		return Selection{}, ErrDenied
	}
	return ref, nil
}

// TaskRebinder must verify the exact transition, including old writer
// termination, from trusted server state. A TaskAuthorizer alone cannot hand off.
type TaskRebinder interface {
	AuthorizeRebind(ctx context.Context, previous, current Attempt) error
}

// Rebind preserves the original expiry and audience. Only node and generation
// may change. The caller must authenticate as the new active attempt.
func (s *Service) Rebind(ctx context.Context, ws, task, id, previousNode string, previousGeneration uint64) (Selection, error) {
	_, ok := s.auth.(TaskRebinder)
	if !ok || previousNode == "" || previousGeneration == 0 {
		return Selection{}, ErrDenied
	}
	o, err := s.lock(ws, id)
	if err != nil {
		return Selection{}, err
	}
	defer o.mu.Unlock()
	ref, err := s.resolve(ctx, ws, task, o.record, true)
	if err != nil || ref.attempt.livePersonal() || ref.attempt.Generation <= previousGeneration {
		return Selection{}, ErrDenied
	}
	old := ref
	old.attempt.Node, old.attempt.Generation = previousNode, previousGeneration
	old.proof, err = s.proof(selectionName(o.record, task))
	if err != nil || !old.proof.valid(o.record, old.attempt) {
		return Selection{}, ErrDenied
	}
	return s.persist(ctx, o.record, ref, &old)
}

func (s *Service) persist(ctx context.Context, r record, ref Selection, old *Selection) (Selection, error) {
	a := ref.attempt
	name := selectionName(r, a.Task)
	prior, err := s.proof(name)
	expires := time.Now().Add(selectionLifetime).UnixNano()
	if old != nil {
		if err != nil || prior != old.proof {
			return Selection{}, ErrDenied
		}
		expires = prior.Expires
	} else if err != os.ErrNotExist {
		if err != nil || prior.Generation > a.Generation {
			return Selection{}, ErrDenied
		}
		if prior.Generation == a.Generation {
			if prior.Binding != prior.binding(r, a) {
				return Selection{}, ErrDenied
			}
			// Repeated selections must not invalidate existing live readers.
			if prior.Expires > time.Now().UnixNano() {
				expires = prior.Expires
			}
		}
	}
	sum, err := s.contentDigest(r)
	if err != nil {
		return Selection{}, err
	}
	if prior.Generation != 0 && prior.Content != sum {
		return Selection{}, ErrDenied
	}
	p := selectionProof{Generation: a.Generation, Expires: expires, Content: sum}
	p.Binding = p.binding(r, a)
	data, _ := json.Marshal(p)
	tmp := stagePrefix + rand.Text()
	out, err := s.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return Selection{}, ErrStorage
	}
	defer s.root.Remove(tmp)
	if _, err = out.Write(data); err == nil {
		err = out.Sync()
	}
	if out.Close() != nil || err != nil {
		return Selection{}, ErrStorage
	}
	if old != nil {
		auth, ok := s.auth.(TaskRebinder)
		if !ok || auth.AuthorizeRebind(ctx, old.attempt, a) != nil || ctx.Err() != nil || !old.proof.valid(r, old.attempt) {
			return Selection{}, ErrDenied
		}
	}
	live, err := s.resolve(ctx, r.Workspace, a.Task, r, old != nil)
	if err != nil || live.attempt != a || time.Now().UnixNano() >= expires {
		return Selection{}, ErrDenied
	}
	if s.root.Rename(tmp, name) != nil || s.syncDir() != nil {
		return Selection{}, ErrStorage
	}
	ref.proof = p
	return ref, nil
}
