package repocache

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/multica-ai/multica/server/internal/util"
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

// Git lists only the outermost selected directories. Keep the complete
// configured list in the grant so changing the resource still invalidates it.
func projectCones(paths []string) []string {
	selected := make(map[string]bool, len(paths))
	for _, dir := range paths {
		selected[dir] = true
	}
	return slices.DeleteFunc(slices.Clone(paths), func(dir string) bool {
		for parent := path.Dir(dir); parent != "."; parent = path.Dir(parent) {
			if selected[parent] {
				return true
			}
		}
		return false
	})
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
	if len(p.SparsePaths) > 0 {
		active, err := readSparseCheckoutPathsContext(ctx, dir)
		if err != nil || !util.SparsePathsEqual(active, projectCones(p.SparsePaths)) {
			return nil, errProjectHandoff
		}
	}
	return os.OpenRoot(dir)
}

// Look up only the requested paths. With -t, Git includes their parent
// trees even for absent files. Check the first missing component separately:
// a path below a tracked file or submodule also yields no tree entry.
// Keep the results local to one validation pass; restore and release each
// check the checkout and its ignore rules again.
func projectEntries(ctx context.Context, bare, dir, ref string, files []protocol.ProjectEdit) (map[string]string, error) {
	entries := make(map[string]string)
	batch := 64
	if runtime.GOOS == "windows" {
		batch = 32 // Leave room for quoting 512-byte paths on the command line.
	}
	for group := range slices.Chunk(files, batch) {
		args := []string{"--literal-pathspecs", "--git-dir", bare, "ls-tree", "-zt", ref, "--"}
		for _, file := range group {
			args = append(args, file.Path)
		}
		raw, err := runGitOutputContext(ctx, args...)
		if err != nil {
			return nil, errProjectHandoff
		}
		for len(raw) > 0 {
			row, rest, ok := bytes.Cut(raw, []byte{0})
			meta, name, found := bytes.Cut(row, []byte{'\t'})
			if !ok || !found || len(name) == 0 {
				return nil, errProjectHandoff
			}
			entries[string(name)] = string(meta)
			raw = rest
		}
		var drafts, parents []string
		for _, file := range group {
			if _, tracked := entries[file.Path]; tracked {
				continue
			}
			if !file.Created || strings.HasPrefix(file.Path, ":") {
				return nil, errProjectHandoff
			}
			parent := path.Dir(file.Path)
			for parent != "." && entries[parent] == "" {
				next := path.Dir(parent)
				if next == "." || entries[next] != "" {
					parents = append(parents, parent)
				}
				parent = next
			}
			if parent != "." && !strings.HasPrefix(entries[parent], "040000 tree ") {
				return nil, errProjectHandoff
			}
			drafts = append(drafts, file.Path)
		}
		if len(parents) > 0 {
			args := []string{"--literal-pathspecs", "--git-dir", bare, "ls-tree", "-z", ref, "--"}
			if raw, err := runGitOutputContext(ctx, append(args, parents...)...); err != nil || len(raw) != 0 {
				return nil, errProjectHandoff
			}
		}
		if len(drafts) > 0 {
			args := []string{"-C", dir, "check-ignore", "--no-index", "--"}
			err := runGitContext(ctx, append(args, drafts...)...)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return nil, errProjectHandoff
			}
		}
	}
	return entries, nil
}

// On restore, an existing untracked directory must already contain a
// receipt file. Every such file is checked before any writes are made.
func draftDirectories(files []protocol.ProjectEdit, restoring *os.Root) map[string]bool {
	dirs := make(map[string]bool)
	for _, file := range files {
		if file.CreatedParents == 0 {
			continue
		}
		if restoring != nil {
			info, err := restoring.Lstat(filepath.FromSlash(file.Path))
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
		}
		dir := path.Dir(file.Path)
		for range file.CreatedParents {
			dirs[dir] = true
			dir = path.Dir(dir)
		}
	}
	return dirs
}

func projectFile(root *os.Root, entries map[string]string, name string, recorded bool, dirs map[string]bool) (protocol.ProjectEdit, error) {
	var out protocol.ProjectEdit
	local, err := filepath.Localize(name)
	if err != nil || !filepath.IsLocal(local) {
		return out, errProjectHandoff
	}
	for current := filepath.Dir(local); current != "."; current = filepath.Dir(current) {
		info, err := root.Lstat(current)
		parent := filepath.ToSlash(current)
		if entries[parent] == "" {
			out.CreatedParents++
			if errors.Is(err, os.ErrNotExist) && !dirs[parent] {
				continue
			}
			// Never adopt an unrelated local directory as a new draft tree.
			if !dirs[parent] {
				return out, errProjectHandoff
			}
		}
		if err != nil || !info.IsDir() {
			return out, errProjectHandoff
		}
	}
	out.Path = name
	executable := false
	if meta, tracked := entries[name]; !tracked {
		out.Created = true
	} else {
		parts := strings.Fields(meta)
		if len(parts) != 3 || (parts[0] != "100644" && parts[0] != "100755") || parts[1] != "blob" {
			return out, errProjectHandoff
		}
		out.BaseBlob = parts[2]
		executable = parts[0] == "100755"
	}
	info, err := root.Lstat(local)
	if out.Created && errors.Is(err, os.ErrNotExist) {
		return out, os.ErrNotExist
	}
	limit := out.ReadLimit()
	if err != nil || limit == 0 || !info.Mode().IsRegular() || info.Size() > int64(limit) || (out.Created && !recorded) {
		return out, errProjectHandoff
	}
	// The editor transfers text only. An executable-bit change belongs to
	// another writer, even if it affects a file we already edited. Windows
	// checkouts do not expose Git's owner-execute bit.
	if runtime.GOOS != "windows" && (info.Mode()&0100 != 0) != executable {
		return out, errProjectHandoff
	}
	f, err := root.Open(local)
	if err != nil {
		return out, errProjectHandoff
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) > limit {
		return out, errProjectHandoff
	}
	out.Content = data
	return out, nil
}

// Match the full set of changes before reading any file. Unrelated
// untracked files never become a source of handoff data.
func verifyProjectWork(ctx context.Context, bare, dir string, h *protocol.ProjectHandoff) error {
	root, err := openProjectCheckout(ctx, bare, dir, h.Checkout)
	if err != nil {
		return err
	}
	defer root.Close()
	git := func(args ...string) ([]byte, error) {
		return runGitOutputContext(ctx, append([]string{"-C", dir, "-c", "core.fsmonitor=false"}, args...)...)
	}
	// Ignore the host's diff.orderFile for both lists. The receipt uses Git's
	// default byte order and does not depend on local presentation settings.
	staged, err := git("diff", "-O"+os.DevNull, "--cached", "--name-only", "-z", "HEAD", "--")
	if err != nil || len(staged) > 0 {
		return errProjectHandoff
	}
	untracked, err := git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return errProjectHandoff
	}
	tracked, err := git("diff", "-O"+os.DevNull, "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", "HEAD", "--")
	if err != nil {
		return errProjectHandoff
	}
	var created, changed strings.Builder
	for _, edit := range h.Files {
		names := &changed
		if edit.Created {
			names = &created
		}
		names.WriteString(edit.Path)
		names.WriteByte(0)
	}
	if string(untracked) != created.String() || string(tracked) != changed.String() {
		return errProjectHandoff
	}
	entries, err := projectEntries(ctx, bare, dir, h.Checkout.Base(), h.Files)
	if err != nil {
		return err
	}
	dirs := draftDirectories(h.Files, nil)
	for _, edit := range h.Files {
		old, err := projectFile(root, entries, edit.Path, edit.Created, dirs)
		if err != nil || old.CreatedParents != edit.CreatedParents || old.BaseBlob != edit.BaseBlob || !bytes.Equal(old.Content, edit.Content) {
			return errProjectHandoff
		}
	}
	return nil
}

func writeProjectFile(root *os.Root, edit protocol.ProjectEdit, create bool, known map[string]bool) error {
	local := filepath.FromSlash(edit.Path)
	if !create {
		return root.WriteFile(local, edit.Content, 0600)
	}
	// Create only the absent suffix proven against the pinned tree. Never
	// use MkdirAll, which can traverse an existing link or recreate a deleted
	// tracked parent.
	var dirs []string
	for dir := filepath.Dir(local); len(dirs) < edit.CreatedParents; dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
	}
	for _, dir := range slices.Backward(dirs) {
		name := filepath.ToSlash(dir)
		if known[name] {
			if info, err := root.Lstat(dir); err != nil || !info.IsDir() {
				return errProjectHandoff
			}
			continue
		}
		if err := root.Mkdir(dir, 0700); err != nil {
			return err
		}
		known[name] = true
	}
	f, err := root.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(edit.Content)
	return errors.Join(err, f.Close())
}

// RestoreProjectWork checks every path and base before writing. Reapplying
// the exact same edit succeeds. A local change always wins over a retry.
func RestoreProjectWork(ctx context.Context, bare, dir string, h *protocol.ProjectHandoff) error {
	return restoreProjectWork(ctx, bare, dir, h, false)
}

func restoreProjectWork(ctx context.Context, bare, dir string, h *protocol.ProjectHandoff, checkOnly bool) error {
	if !h.Valid() || len(h.Checkout.Repositories) != 0 {
		return errProjectHandoff
	}
	root, err := openProjectCheckout(ctx, bare, dir, h.Checkout)
	if err != nil {
		return err
	}
	defer root.Close()
	var pending []protocol.ProjectEdit
	entries, err := projectEntries(ctx, bare, dir, h.Checkout.Base(), h.Files)
	if err != nil {
		return err
	}
	dirs := draftDirectories(h.Files, root)
	for _, edit := range h.Files {
		old, err := projectFile(root, entries, edit.Path, edit.Created, dirs)
		if old.CreatedParents != edit.CreatedParents {
			return errProjectHandoff
		}
		if edit.Created && errors.Is(err, os.ErrNotExist) {
			pending = append(pending, edit)
			continue
		}
		if err != nil || old.BaseBlob != edit.BaseBlob {
			return errProjectHandoff
		}
		if bytes.Equal(old.Content, edit.Content) {
			continue
		}
		if edit.Created || !matchesProjectBase(ctx, dir, h.Checkout.Base(), old) {
			return errProjectHandoff
		}
		pending = append(pending, edit)
	}
	if checkOnly {
		return nil
	}
	for _, edit := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := writeProjectFile(root, edit, edit.Created, dirs); err != nil {
			return errProjectHandoff
		}
	}
	return nil
}

// ProjectEditor records only writes routed through the daemon. A raw diff
// cannot prove how an unobserved change was produced.
type ProjectEditor struct {
	mu               sync.Mutex
	bare, dir        string
	expected         protocol.ProjectHandoff
	closed           bool
	allowCreate      bool
	allowDirectories bool
}

func NewProjectEditor(bare, dir string, work *protocol.ProjectHandoff, allowCreate bool) *ProjectEditor {
	return &ProjectEditor{allowCreate: allowCreate, bare: bare, dir: dir, expected: protocol.ProjectHandoff{Checkout: work.Checkout, Files: slices.Clone(work.Files)}}
}

// Only the original Git blob or the exact last mediated edit can be read
// or replaced. In particular, local build output is never project input.
func (e *ProjectEditor) current(ctx context.Context, path string, allowCreate bool) (*os.Root, protocol.ProjectEdit, int, error) {
	var empty protocol.ProjectEdit
	if e.closed || ctx.Err() != nil || !filepath.IsAbs(path) {
		return nil, empty, -1, errProjectHandoff
	}
	rel, err := filepath.Rel(e.dir, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, empty, -1, errProjectHandoff
	}
	name := filepath.ToSlash(rel)
	if !e.expected.Checkout.IncludesFile(name) {
		return nil, empty, -1, errProjectHandoff
	}
	files := e.expected.Files
	index := slices.IndexFunc(files, func(file protocol.ProjectEdit) bool { return file.Path == name })
	created := index >= 0 && files[index].Created
	root, err := openProjectCheckout(ctx, e.bare, e.dir, e.expected.Checkout)
	if err != nil {
		return nil, empty, -1, err
	}
	entries, err := projectEntries(ctx, e.bare, e.dir, e.expected.Checkout.Base(), []protocol.ProjectEdit{{Path: name, Created: created || allowCreate}})
	if err != nil {
		root.Close()
		return nil, empty, -1, err
	}
	old, err := projectFile(root, entries, name, created, draftDirectories(files, nil))
	if (index >= 0 && old.CreatedParents != files[index].CreatedParents) ||
		(index < 0 && old.CreatedParents > 0 && !e.allowDirectories) {
		root.Close()
		return nil, empty, -1, errProjectHandoff
	}
	if allowCreate && index < 0 && old.Created && errors.Is(err, os.ErrNotExist) {
		return root, old, index, nil
	}
	if err != nil || (index >= 0 && !bytes.Equal(old.Content, files[index].Content)) || (index < 0 && !matchesProjectBase(ctx, e.dir, e.expected.Checkout.Base(), old)) {
		root.Close()
		return nil, empty, -1, errProjectHandoff
	}
	return root, old, index, nil
}

func (e *ProjectEditor) Read(ctx context.Context, path string) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	root, file, index, err := e.current(ctx, path, true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if index < 0 && file.CanReportAbsence() {
		return nil, protocol.ErrProjectFileAbsent
	}
	if !file.Readable() {
		return nil, errProjectHandoff
	}
	return file.Content, nil
}

func (e *ProjectEditor) Write(ctx context.Context, path string, content []byte) error {
	return e.write(ctx, path, content, nil)
}
func (e *ProjectEditor) write(ctx context.Context, path string, content []byte, accept func(protocol.ProjectHandoff) bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(content) > protocol.MaxProjectEditBytes {
		return errProjectHandoff
	}
	root, old, index, err := e.current(ctx, path, e.allowCreate)
	if err != nil {
		return err
	}
	defer root.Close()
	create := old.Created && index < 0
	next := e.expected
	next.Files = slices.Clone(next.Files)
	if index >= 0 {
		next.Files = slices.Delete(next.Files, index, index+1)
	}
	old.Content = bytes.Clone(content)
	if !(&protocol.ProjectHandoff{Checkout: next.Checkout, Files: []protocol.ProjectEdit{old}}).Valid() {
		return errProjectHandoff
	}
	if !matchesProjectBase(ctx, e.dir, e.expected.Checkout.Base(), old) {
		next.Files = append(next.Files, old)
	}
	slices.SortFunc(next.Files, func(a, b protocol.ProjectEdit) int { return strings.Compare(a.Path, b.Path) })
	if !next.Valid() || (accept != nil && !accept(next)) {
		return errProjectHandoff
	}
	if err := writeProjectFile(root, old, create, draftDirectories(e.expected.Files, nil)); err != nil {
		return errProjectHandoff
	}
	e.expected = next
	return nil
}

// Compare the pinned blob directly unless Git expanded LF to CRLF at
// checkout. Only that reversible conversion is permitted. Never run a
// repository's clean filter to decide whether local changes can be replaced.
func matchesProjectBase(ctx context.Context, dir, ref string, edit protocol.ProjectEdit) bool {
	if edit.Created {
		return false
	}
	if originalBlob(edit) {
		return true
	}
	if !bytes.Contains(edit.Content, []byte("\r\n")) {
		return false
	}
	lf := bytes.ReplaceAll(edit.Content, []byte("\r\n"), []byte("\n"))
	// Reject mixed endings and lone carriage returns.
	if bytes.IndexByte(lf, '\r') >= 0 || len(lf)+bytes.Count(lf, []byte("\n")) != len(edit.Content) {
		return false
	}
	edit.Content = lf
	if !originalBlob(edit) {
		return false
	}
	// Consult the pinned attributes, never a worktree edit to .gitattributes.
	out, err := runGitOutputContext(ctx, "-C", dir, "check-attr", "--source="+ref, "-z", "text", "eol", "crlf", "--", edit.Path)
	fields := bytes.Split(out, []byte{0})
	if err != nil || len(fields) != 10 {
		return false
	}
	text, eol, legacy := string(fields[2]), string(fields[5]), string(fields[8])
	if text == "unset" || (text == "unspecified" && legacy != "unspecified") {
		return false
	}
	switch eol {
	case "crlf":
		return true
	case "unspecified":
		// An explicit checkout setting wins over core.eol. In particular,
		// autocrlf=input is not a Boolean and must never expand line feeds.
		auto, err := runGitOutputContext(ctx, "-C", dir, "config", "--default=false", "--bool", "--get", "core.autocrlf")
		if err != nil {
			return false
		}
		if strings.TrimSpace(string(auto)) == "true" {
			return true
		}
		if text == "set" || text == "auto" {
			value, err := runGitOutputContext(ctx, "-C", dir, "config", "--default=native", "--get", "core.eol")
			style := strings.ToLower(strings.TrimSpace(string(value)))
			return err == nil && (style == "crlf" || (style == "native" && runtime.GOOS == "windows"))
		}
	}
	return false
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
	if !e.expected.Valid() || verifyProjectWork(ctx, e.bare, e.dir, &e.expected) != nil {
		return nil, errProjectHandoff
	}
	return &e.expected, nil
}
