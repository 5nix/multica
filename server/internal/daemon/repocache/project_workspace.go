package repocache

import (
	"context"
	"path/filepath"
	"slices"
	"sync"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

// A workspace owns its editors. Writes in different repositories share
// the same transfer budget and are released together or not at all.
type ProjectWorkspace struct {
	mu       sync.Mutex
	checkout protocol.ProjectCheckout
	plan     protocol.ProjectPlan
	editors  []*ProjectEditor
	closed   bool
}

type ProjectTree struct {
	Bare, Dir string
}

type ProjectWriteOptions struct {
	CreateFiles       bool
	CreateDirectories bool
}

func RestoreProjectWorkspace(ctx context.Context, trees []ProjectTree, work *protocol.ProjectHandoff, options ProjectWriteOptions) (*ProjectWorkspace, error) {
	if !work.Valid() || len(trees) != len(work.Checkout.Members()) {
		return nil, errProjectHandoff
	}
	w := &ProjectWorkspace{checkout: work.Checkout, plan: slices.Clone(work.Plan)}
	for i, repo := range work.Checkout.Members() {
		part := work.ForRepository(repo)
		tree := trees[i]
		// Validate the entire set before changing any tree. Recheck each
		// destination immediately before writing so a late conflict wins.
		if len(trees) > 1 {
			if err := restoreProjectWork(ctx, tree.Bare, tree.Dir, &part, true); err != nil {
				return nil, err
			}
		}
		editor := NewProjectEditor(tree.Bare, tree.Dir, &part, options.CreateFiles)
		editor.allowDirectories = options.CreateFiles && options.CreateDirectories
		w.editors = append(w.editors, editor)
	}
	for _, e := range w.editors {
		if err := RestoreProjectWork(ctx, e.bare, e.dir, &e.expected); err != nil {
			return nil, err
		}
	}
	return w, nil
}

func (w *ProjectWorkspace) editor(name string) *ProjectEditor {
	if !w.closed && filepath.IsAbs(name) {
		for _, e := range w.editors {
			rel, err := filepath.Rel(e.dir, name)
			if err == nil && filepath.IsLocal(rel) {
				return e
			}
		}
	}
	return nil
}

func (w *ProjectWorkspace) Read(ctx context.Context, name string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if e := w.editor(name); e != nil {
		return e.Read(ctx, name)
	}
	return nil, errProjectHandoff
}

func (w *ProjectWorkspace) Write(ctx context.Context, name string, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.editor(name)
	if e == nil {
		return errProjectHandoff
	}
	return e.write(ctx, name, data, func(next protocol.ProjectHandoff) bool { return w.snapshot(e, next).Valid() })
}

// RecordPlan replaces the work list across all repositories. An explicit
// empty list clears it; a turn with no plan preserves the previous list.
func (w *ProjectWorkspace) RecordPlan(plan protocol.ProjectPlan) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || plan == nil || !plan.Valid() {
		return false
	}
	w.plan = slices.Clone(plan)
	return true
}

func (w *ProjectWorkspace) snapshot(changing *ProjectEditor, next protocol.ProjectHandoff) *protocol.ProjectHandoff {
	out := &protocol.ProjectHandoff{Checkout: w.checkout, Plan: w.plan}
	for _, e := range w.editors {
		part := e.expected
		if e == changing {
			part = next
		}
		for _, edit := range part.Files {
			if len(w.checkout.Repositories) > 0 {
				edit.ResourceID = part.Checkout.ResourceID
			}
			out.Files = append(out.Files, edit)
		}
	}
	return out
}

func (w *ProjectWorkspace) Finish(ctx context.Context) (*protocol.ProjectHandoff, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, errProjectHandoff
	}
	w.closed = true
	for _, e := range w.editors {
		if _, err := e.Finish(ctx); err != nil {
			return nil, err
		}
	}
	out := w.snapshot(nil, protocol.ProjectHandoff{})
	if !out.Valid() {
		return nil, errProjectHandoff
	}
	return out, nil
}
