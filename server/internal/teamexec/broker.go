//go:build darwin || linux

// Package teamexec models a local synthetic broker. Only the broker can
// access its private store. No process sandbox or real provider is supported.
package teamexec

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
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
}

// Registration uses local object identity. Matching a node's labels alone
// conveys no authority. Only the trusted fixture provisions tasks and nodes.
type broker struct {
	root       *os.Root
	registered map[*node]node
}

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

func (b *broker) update(id binding, change func(*record) error) error {
	name := "task-" + key(id.Workspace, id.Task)
	return b.locked(func() error {
		var r record
		data, err := b.root.ReadFile(name)
		if err == nil {
			if json.Unmarshal(data, &r) != nil || r.Binding != id || r.Status == "" {
				return denied
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := change(&r); err != nil {
			return err
		}
		data, err = json.Marshal(r)
		if err != nil {
			return err
		}
		tmp := name + ".new"
		f, err := b.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer b.root.Remove(tmp)
		_, err = f.Write(data)
		if closeErr := f.Close(); err != nil {
			return err
		} else if closeErr != nil {
			return closeErr
		}
		return b.root.Rename(tmp, name)
	})
}

func (b *broker) provision(id binding) error {
	if id.Workspace == "" || id.User == "" || id.Base == "" || id.Repository == "" || id.Task == "" {
		return denied
	}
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
	if !ok || n == nil || registered != *n || registered.Subscription == "" ||
		(registered.Provider != "fake-a" && registered.Provider != "fake-b") {
		return nil, denied
	}
	a := &attempt{broker: b}
	err := b.update(id, func(r *record) error {
		if r.Status != "ready" || generation == 0 || generation != r.Generation+1 {
			return denied
		}
		r.Node, r.Generation, r.Status = registered, generation, "active"
		a.issued = *r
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
		if *r != a.issued || (status != "ready" && status != "lost") {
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
