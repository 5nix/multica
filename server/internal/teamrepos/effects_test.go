package teamrepos

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func openWriter(t *testing.T, dir string) *fixture {
	f := openLocal(t, dir)
	f.binding.Operation = Push
	f.binding.EffectID = "synthetic-effect"
	f.binding.Initiator.Session = "synthetic-session"
	return f
}

func dispatch(t *testing.T, f *fixture) error {
	return f.Service.Write(t.Context(), f.binding.Claim, 2, f.binding.Operation)
}

func TestLocalEffectReplay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openWriter(t, dir)
	f.change(t, 0, Select, 2)
	want(t, dispatch(t, f), nil)
	f.binding.EffectID = "unknown"
	f.writeErr = context.DeadlineExceeded
	want(t, dispatch(t, f), ErrUncertain)
	f.change(t, 1, Select, 2, 3)
	want(t, f.Close(), nil)
	raw, err := os.ReadFile(filepath.Join(dir, stateName))
	want(t, err, nil)
	for _, secret := range []string{"synthetic-session", "synthetic-effect", "runtime"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("stored binding data")
		}
	}
	f = openWriter(t, dir)
	f.binding.Generation++
	f.binding.Runtime = "replacement"
	want(t, dispatch(t, f), ErrDuplicate)
	f.actor.User = "b"
	f.binding.Initiator = f.actor
	want(t, dispatch(t, f), ErrDenied)
	f.change(t, 0, Select, 2)
	want(t, dispatch(t, f), ErrDuplicate)
	f.binding.EffectID = "unknown"
	want(t, dispatch(t, f), ErrUncertain)
	if f.writes.Load() != 0 {
		t.Fatal("replayed effect")
	}
	f.binding.Task = "new"
	f.binding.RootTaskID = f.binding.Task
	want(t, dispatch(t, f), nil)
	f.actor.Workspace, f.install.Workspace = "other", "other"
	f.binding.Workspace, f.binding.Scope, f.binding.Initiator = "other", f.install.Scope, f.actor
	f.add(2)
	f.change(t, 0, Select, 2)
	want(t, dispatch(t, f), nil)
	if f.writes.Load() != 2 {
		t.Fatal("independent effects blocked")
	}
}

type writeHook struct {
	GitHub
	run func()
}

func (h writeHook) Write(context.Context, Binding, Operation) error {
	h.run()
	return nil
}

func TestLocalEffectSaveFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openWriter(t, dir)
	f.change(t, 0, Select, 2)
	block := filepath.Join(dir, tempName)
	want(t, os.Mkdir(block, 0700), nil)
	want(t, dispatch(t, f), ErrUncertain)
	want(t, os.Remove(block), nil)
	want(t, dispatch(t, f), ErrUncertain)
	if f.writes.Load() != 0 {
		t.Fatal("dispatched without durable reservation")
	}
	f.binding.EffectID = "second"
	calls := 0
	f.github = writeHook{f, func() {
		calls++
		want(t, os.Mkdir(block, 0700), nil)
	}}
	want(t, dispatch(t, f), ErrUncertain)
	want(t, os.Remove(block), nil)
	want(t, dispatch(t, f), ErrUncertain)
	if calls != 1 {
		t.Fatal("retried after completion save failed")
	}
	want(t, f.Close(), nil)
	f = openWriter(t, dir)
	f.binding.EffectID = "second"
	want(t, dispatch(t, f), ErrUncertain)
	f.binding.EffectID = "fresh"
	want(t, dispatch(t, f), nil)
	if f.writes.Load() != 1 {
		t.Fatal("unexpected recovery dispatch count")
	}
}

func TestLocalEffectInterruptionAndClose(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openWriter(t, dir)
	f.change(t, 0, Select, 2)
	started, release := make(chan struct{}), make(chan struct{})
	f.github = writeHook{f, func() { close(started); <-release }}
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	done := make(chan error, 1)
	go func() { done <- dispatch(t, f) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("dispatch failed: %v", err)
	}
	want(t, dispatch(t, f), ErrUncertain)
	// Reopen a copy of exactly what was on disk at dispatch.
	copyDir := filepath.Join(t.TempDir(), "copy")
	want(t, os.Mkdir(copyDir, 0700), nil)
	raw, err := os.ReadFile(filepath.Join(dir, stateName))
	want(t, err, nil)
	want(t, os.WriteFile(filepath.Join(copyDir, stateName), raw, 0600), nil)
	recovered := openWriter(t, copyDir)
	want(t, dispatch(t, recovered), ErrUncertain)
	if recovered.writes.Load() != 0 {
		t.Fatal("redispatched interrupted write")
	}
	closed := make(chan error, 2)
	for range 2 {
		go func() { closed <- f.Close() }()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		closing := f.closed
		f.mu.Unlock()
		if closing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("close did not start")
		}
		runtime.Gosched()
	}
	if _, err := NewLocal(f, f, dir); !errors.Is(err, os.ErrExist) {
		t.Fatal("released lock during dispatch")
	}
	want(t, dispatch(t, f), ErrDenied)
	want(t, f.reserve(effectKey("w", "task", "fresh"), authorization{}), ErrDenied)
	unblock.Do(func() { close(release) })
	want(t, <-done, nil)
	for range 2 {
		want(t, <-closed, nil)
	}
	want(t, dispatch(t, openWriter(t, dir)), ErrDuplicate)
}

func TestLocalLegacyEffectUpgrade(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	want(t, os.Mkdir(dir, 0700), nil)
	legacy := []byte(`[{"Workspace":"w","Source":"personal","AccountID":1,"InstallationID":10,"User":"a","Version":1,"All":false,"Selected":[2]}]`)
	path := filepath.Join(dir, stateName)
	write := func(data []byte) {
		raw, err := json.Marshal(snapshotFile{data, sha256.Sum256(data)})
		want(t, err, nil)
		want(t, os.WriteFile(path, raw, 0600), nil)
	}
	write(legacy)
	f := openWriter(t, dir)
	f.verify(t, 1, false, 2)
	want(t, dispatch(t, f), nil)
	want(t, f.Close(), nil)
	f = openWriter(t, dir)
	want(t, dispatch(t, f), ErrDuplicate)
	want(t, f.Close(), nil)
	raw, err := os.ReadFile(path)
	want(t, err, nil)
	var state snapshotFile
	want(t, json.Unmarshal(raw, &state), nil)
	write(bytes.Replace(state.Records, []byte("completed"), []byte("unexpected"), 1))
	_, err = NewLocal(f, f, dir)
	want(t, err, errInvalidState)
}

func TestReservedPublicationBindsApprovedContent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openWriter(t, dir)
	f.change(t, 0, Select, 2)
	f.binding.ApprovedWrite = strings.Repeat("1", 64)
	a, err := f.authorize(t.Context(), f.binding.Claim, 2, Push)
	want(t, err, nil)
	key := effectKey("w", "task", f.binding.EffectID)
	want(t, f.reserve(key, a), nil)
	f.inFlight.Done()
	want(t, f.Close(), nil)
	f = openWriter(t, dir)
	defer f.Close()
	a.Generation++
	a.Runtime = "successor"
	want(t, f.reserve(key, a), ErrUncertain)
	a.ApprovedWrite = strings.Repeat("2", 64)
	want(t, f.reserve(key, a), ErrDenied)
}
