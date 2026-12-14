package repocache

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

var errProjectHandoff = errors.New("project work cannot be transferred safely")

// PinProjectBranch checks the fresh checkout against the authorized
// remote branch. A retry can follow a fast-forward but never a replacement
// history or a tag that happens to have the same name.
func PinProjectBranch(ctx context.Context, bare, dir string, p protocol.ProjectCheckout) (protocol.ProjectCheckout, error) {
	if !p.Grant() || bare == "" {
		return p, errProjectHandoff
	}
	remote := "refs/remotes/origin/" + p.Ref
	if p.Ref == "" {
		remote = getRemoteDefaultBranchContext(ctx, bare)
		if !strings.HasPrefix(remote, "refs/remotes/origin/") {
			return p, errProjectHandoff
		}
	} else if runGitContext(ctx, "check-ref-format", remote) != nil {
		return p, errProjectHandoff
	}
	head, err := resolveCommitContext(ctx, dir, "HEAD")
	if err != nil {
		return p, errProjectHandoff
	}
	tip, err := resolveCommitContext(ctx, bare, remote)
	if err != nil {
		return p, errProjectHandoff
	}
	if p.Commit == "" {
		if head != tip {
			return p, errProjectHandoff
		}
		p.Commit = head
	} else if head != p.Commit || runGitContext(ctx, "-C", bare, "merge-base", "--is-ancestor", head, tip) != nil {
		return p, errProjectHandoff
	}
	if !p.Pinned() {
		return p, errProjectHandoff
	}
	return p, nil
}

func openProjectCheckout(ctx context.Context, bare, dir string, p protocol.ProjectCheckout) (*os.Root, error) {
	if !p.Pinned() || bare == "" || filepath.Base(dir) != repoNameFromURL(p.URL) {
		return nil, errProjectHandoff
	}
	for _, path := range []string{dir, filepath.Join(dir, ".git")} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return nil, errProjectHandoff
		}
	}
	if !CheckoutBelongsTo(ctx, bare, dir) {
		return nil, errProjectHandoff
	}
	head, err := runGitOutputContext(ctx, "-C", dir, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(string(head)) != p.Base() {
		return nil, errProjectHandoff
	}
	return os.OpenRoot(dir)
}

func projectFile(ctx context.Context, root *os.Root, bare, ref, name string) (protocol.ProjectEdit, error) {
	var out protocol.ProjectEdit
	local, err := filepath.Localize(name)
	if err != nil || !filepath.IsLocal(local) {
		return out, errProjectHandoff
	}
	for current := local; current != "."; current = filepath.Dir(current) {
		info, err := root.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || (current == local && (!info.Mode().IsRegular() || info.Size() > protocol.MaxProjectEditBytes)) {
			return out, errProjectHandoff
		}
	}
	entry, err := runGitOutputContext(ctx, "--literal-pathspecs", "--git-dir", bare, "ls-tree", "-z", ref, "--", name)
	meta, file, ok := strings.Cut(string(entry), "\t")
	parts := strings.Fields(meta)
	if err != nil || !ok || file != name+"\x00" || len(parts) != 3 || (parts[0] != "100644" && parts[0] != "100755") || parts[1] != "blob" {
		return out, errProjectHandoff
	}
	f, err := root.Open(local)
	if err != nil {
		return out, errProjectHandoff
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, protocol.MaxProjectEditBytes+1))
	if err != nil || len(data) > protocol.MaxProjectEditBytes {
		return out, errProjectHandoff
	}
	return protocol.ProjectEdit{Path: name, BaseBlob: parts[2], Content: data}, nil
}

// CaptureProjectWork runs under the old task's execution lock, after the
// provider exits. Reject untracked paths without reading their contents.
func CaptureProjectWork(ctx context.Context, bare, dir string, p protocol.ProjectCheckout) (*protocol.ProjectHandoff, error) {
	root, err := openProjectCheckout(ctx, bare, dir, p)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	for _, args := range [][]string{{"ls-files", "--others", "--exclude-standard", "-z"}, {"diff", "--cached", "--name-only", "-z", "HEAD", "--"}} {
		extra, err := runGitOutputContext(ctx, append([]string{"-C", dir, "-c", "core.fsmonitor=false"}, args...)...)
		if err != nil || len(extra) != 0 {
			return nil, errProjectHandoff
		}
	}
	names, err := runGitOutputContext(ctx, "-C", dir, "-c", "core.fsmonitor=false", "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", "HEAD", "--")
	if err != nil || len(names) > 64*513 {
		return nil, errProjectHandoff
	}
	out := &protocol.ProjectHandoff{Checkout: p}
	for _, name := range strings.Split(string(names), "\x00") {
		if name == "" {
			continue
		}
		edit, err := projectFile(ctx, root, bare, p.Base(), name)
		if err != nil {
			return nil, err
		}
		out.Files = append(out.Files, edit)
		if !out.Valid() {
			return nil, errProjectHandoff
		}
	}
	return out, nil
}

// RestoreProjectWork checks every path and base before writing. Reapplying
// the exact same edit succeeds. A local change always wins over a retry.
func RestoreProjectWork(ctx context.Context, bare, dir string, h *protocol.ProjectHandoff) error {
	if !h.Valid() {
		return errProjectHandoff
	}
	root, err := openProjectCheckout(ctx, bare, dir, h.Checkout)
	if err != nil {
		return err
	}
	defer root.Close()
	var pending []protocol.ProjectEdit
	for _, edit := range h.Files {
		old, err := projectFile(ctx, root, bare, h.Checkout.Base(), edit.Path)
		if err != nil || old.BaseBlob != edit.BaseBlob {
			return errProjectHandoff
		}
		if bytes.Equal(old.Content, edit.Content) {
			continue
		}
		if !originalBlob(old) {
			return errProjectHandoff
		}
		pending = append(pending, edit)
	}
	for _, edit := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := root.WriteFile(filepath.FromSlash(edit.Path), edit.Content, 0600); err != nil {
			return errProjectHandoff
		}
	}
	return nil
}

// ProjectEditor records only writes routed through the daemon. A raw diff
// cannot prove how an unobserved change was produced.
type ProjectEditor struct {
	mu        sync.Mutex
	bare, dir string
	expected  protocol.ProjectHandoff
	closed    bool
}

func NewProjectEditor(bare, dir string, work *protocol.ProjectHandoff) *ProjectEditor {
	return &ProjectEditor{bare: bare, dir: dir, expected: protocol.ProjectHandoff{Checkout: work.Checkout, Files: slices.Clone(work.Files)}}
}

func (e *ProjectEditor) Write(ctx context.Context, path string, content []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || ctx.Err() != nil || !filepath.IsAbs(path) || len(content) > protocol.MaxProjectEditBytes {
		return errProjectHandoff
	}
	rel, err := filepath.Rel(e.dir, path)
	if err != nil || !filepath.IsLocal(rel) {
		return errProjectHandoff
	}
	root, err := openProjectCheckout(ctx, e.bare, e.dir, e.expected.Checkout)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.ToSlash(rel)
	old, err := projectFile(ctx, root, e.bare, e.expected.Checkout.Base(), name)
	if err != nil {
		return err
	}
	next := e.expected
	next.Files = slices.Clone(next.Files)
	index := slices.IndexFunc(next.Files, func(file protocol.ProjectEdit) bool { return file.Path == name })
	if index >= 0 {
		if !bytes.Equal(old.Content, next.Files[index].Content) {
			return errProjectHandoff
		}
		next.Files = slices.Delete(next.Files, index, index+1)
	} else if !originalBlob(old) {
		return errProjectHandoff
	}
	old.Content = bytes.Clone(content)
	if !(&protocol.ProjectHandoff{Checkout: next.Checkout, Files: []protocol.ProjectEdit{old}}).Valid() {
		return errProjectHandoff
	}
	if !originalBlob(old) {
		next.Files = append(next.Files, old)
	}
	slices.SortFunc(next.Files, func(a, b protocol.ProjectEdit) int { return strings.Compare(a.Path, b.Path) })
	if !next.Valid() {
		return errProjectHandoff
	}
	if err := root.WriteFile(rel, content, 0600); err != nil {
		return errProjectHandoff
	}
	e.expected = next
	return nil
}

func originalBlob(edit protocol.ProjectEdit) bool {
	sum := sha1.New()
	fmt.Fprintf(sum, "blob %d\x00", len(edit.Content))
	sum.Write(edit.Content)
	return fmt.Sprintf("%x", sum.Sum(nil)) == edit.BaseBlob
}

// Finish releases only the mediated edits, never arbitrary bytes from disk.
func (e *ProjectEditor) Finish(ctx context.Context) (*protocol.ProjectHandoff, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, errProjectHandoff
	}
	e.closed = true
	observed, err := CaptureProjectWork(ctx, e.bare, e.dir, e.expected.Checkout)
	if err != nil || observed.Digest() != e.expected.Digest() {
		return nil, errProjectHandoff
	}
	return &e.expected, nil
}
