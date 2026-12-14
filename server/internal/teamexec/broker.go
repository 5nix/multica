//go:build darwin || linux

// Package teamexec models a local synthetic broker. Only the broker can
// access its private store. Only isolated fixture programs are supported.
package teamexec

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"unicode/utf8"
)

var denied = errors.New("synthetic operation denied")

type binding struct {
	Workspace, User, Base, Repository, Task string
}

type node struct {
	Provider, Subscription string
}

type record struct {
	Binding    binding
	Node       node
	Generation uint64
	Status     string
	Handoff    handoff `json:",omitzero"`
}

// A summary can change while the same writer holds the claim.
func (r record) claim() record {
	r.Handoff = handoff{}
	return r
}

// Registration uses local object identity. Matching a node's labels alone
// conveys no authority. Only the trusted fixture provisions tasks and nodes.
type broker struct {
	root       *os.Root
	registered map[*node]node
	// Only the trusted controller supplies immutable, base-specific packages.
	packages map[packageKey]string
}

type packageKey struct{ base, name string }

func key(parts ...string) string {
	data, _ := json.Marshal(parts)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// Each operation opens an independent lock descriptor. Hold the lock through
// the actual I/O so a successful stop fences every outstanding tool call.
func (b *broker) locked(fn func() error) error {
	dir, err := b.root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(dir.Fd()), syscall.LOCK_UN)
	return fn()
}

const maxRecordBytes = 64 << 10

func validLabel(s string) bool {
	return len(s) > 0 && len(s) <= 1024 && utf8.ValidString(s)
}

func (id binding) valid() bool {
	return validLabel(id.Workspace) && validLabel(id.User) && validLabel(id.Task) &&
		validLabel(id.Repository) && validLabel(id.Base)
}

func (n node) valid() bool {
	return validLabel(n.Subscription) && (n.Provider == "fake-a" || n.Provider == "fake-b")
}

func (r record) valid() bool {
	if r.Handoff != (handoff{}) && !r.Handoff.valid(r.Generation) {
		return false
	}
	if r.Generation == 0 {
		return r.Node == (node{}) && (r.Status == "ready" || r.Status == "revoked")
	}
	return r.Node.valid() && (r.Status == "active" || r.Status == "lost" || r.Status == "ready" || r.Status == "revoked")
}

func digest(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// The commit digest covers the exact canonical record. A previous copy
// permits rollback if publication stopped between the two renames. Neither
// file is an authority against an actor controlling the entire store.
func (b *broker) load(id binding) (record, error) {
	var r record
	if !id.valid() {
		return r, denied
	}
	name := "task-" + key(id.Workspace, id.Task)
	data, err := readBounded(b.root, name, maxRecordBytes)
	sum, sumErr := readBounded(b.root, name+".sum", sha256.Size)
	if errors.Is(err, fs.ErrNotExist) && errors.Is(sumErr, fs.ErrNotExist) {
		if _, e := b.root.Lstat(name + ".prev"); !errors.Is(e, fs.ErrNotExist) {
			return r, denied
		}
		return r, nil
	}
	// An empty digest marks an interrupted first provision. Only a
	// canonical initial record may be discarded in this state.
	if sumErr == nil && bytes.Equal(sum, digest(nil)) {
		if errors.Is(err, fs.ErrNotExist) {
			return r, nil
		}
		initial, _ := json.Marshal(record{Binding: id, Status: "ready"})
		if err != nil || !bytes.Equal(data, initial) {
			return r, denied
		}
		return r, nil
	}
	if err != nil || sumErr != nil {
		return r, denied
	}
	rollback := !bytes.Equal(sum, digest(data))
	if rollback {
		data, err = readBounded(b.root, name+".prev", maxRecordBytes)
		if err != nil || !bytes.Equal(sum, digest(data)) {
			return r, denied
		}
	}
	if json.Unmarshal(data, &r) != nil || r.Binding != id || !r.valid() {
		return record{}, denied
	}
	canonical, _ := json.Marshal(r)
	if !bytes.Equal(data, canonical) {
		return record{}, denied
	}
	if rollback {
		if err := replace(b.root, name, name+".new", data); err != nil {
			return record{}, err
		}
	}
	if err := discardStage(b.root, name+".prev"); err != nil {
		return record{}, err
	}
	return r, nil
}

func (b *broker) update(id binding, change func(*record) error) error {
	return b.locked(func() error {
		r, err := b.load(id)
		if err != nil {
			return err
		}
		old := r
		if err := change(&r); err != nil {
			return err
		}
		if !r.valid() || r.Binding != id {
			return denied
		}
		name := "task-" + key(id.Workspace, id.Task)
		if err := discardStage(b.root, name+".sum.new"); err != nil {
			return err
		}
		if old.Status == "" {
			if err := replace(b.root, name+".sum", name+".sum.new", digest(nil)); err != nil {
				return err
			}
		} else {
			before, _ := json.Marshal(old)
			if err := replace(b.root, name+".prev", name+".new", before); err != nil {
				return err
			}
		}
		data, _ := json.Marshal(r)
		if err := replace(b.root, name, name+".new", data); err != nil {
			return err
		}
		if err := publish(b.root, name+".sum", name+".sum.new", digest(data)); err != nil {
			return err
		}
		if err := syncDir(b.root); err != nil {
			// The rename is visible but durability is uncertain. Fence
			// the task before releasing the directory lock.
			return errors.Join(err, b.root.Remove(name+".sum"), syncDir(b.root))
		}
		// A leftover backup is also collected on the next locked load.
		_ = discardStage(b.root, name+".prev")
		return nil
	})
}

func (b *broker) provision(id binding) error {
	return b.update(id, func(r *record) error {
		if r.Status != "" {
			return denied
		}
		*r = record{Binding: id, Status: "ready"}
		return nil
	})
}

type attempt struct {
	broker *broker
	issued record
}

// Only the bound attempt.tool method is passed to the synthetic model.
func (b *broker) start(id binding, n *node, generation uint64) (*attempt, error) {
	registered, ok := b.registered[n]
	if !ok || n == nil || registered != *n || !registered.valid() {
		return nil, denied
	}
	a := &attempt{broker: b}
	err := b.update(id, func(r *record) error {
		if r.Status != "ready" || generation == 0 || generation != r.Generation+1 {
			return denied
		}
		r.Node, r.Generation, r.Status = registered, generation, "active"
		if r.Handoff.Generation != r.Generation-1 {
			r.Handoff = handoff{}
		}
		a.issued = r.claim()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

// A disconnected writer stays blocked indefinitely. Only a trusted stop
// confirmation for that exact attempt permits the next generation.
func (a *attempt) transition(status string) error {
	return a.broker.update(a.issued.Binding, func(r *record) error {
		if r.Status == "lost" && status == "ready" {
			r.Status = "active"
		}
		if r.claim() != a.issued || (status != "ready" && status != "lost") {
			return denied
		}
		r.Status = status
		return nil
	})
}

func (b *broker) revoke(id binding) error {
	return b.update(id, func(r *record) error {
		if r.Status == "" {
			return denied
		}
		r.Status = "revoked"
		return nil
	})
}
