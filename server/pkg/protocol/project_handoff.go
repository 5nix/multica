package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

const DaemonCapabilityProjectHandoffV2 = "project-handoff-v2"
const DaemonCapabilityProjectCreateV1 = "project-create-v1"
const DaemonCapabilityProjectSparseV1 = "project-sparse-v1"
const DaemonCapabilityProjectBranchV1 = "project-branch-v1"

// Ref is the configured project resource. For a branch the first worker
// binds it to the actual checkout commit before reporting any edits.
type ProjectCheckout struct {
	ProjectID   string   `json:"project_id"`
	ResourceID  string   `json:"resource_id"`
	URL         string   `json:"url"`
	Ref         string   `json:"ref"`
	Commit      string   `json:"commit,omitempty"`
	SparsePaths []string `json:"sparse_paths,omitempty"`
}

func projectCommit(ref string) bool {
	if len(ref) != 40 || ref != strings.ToLower(ref) {
		return false
	}
	_, err := hex.DecodeString(ref)
	return err == nil
}

func (p ProjectCheckout) Base() string {
	if p.Commit != "" {
		return p.Commit
	}
	return p.Ref
}

func (p ProjectCheckout) Grant() bool {
	if p.ProjectID == "" || p.ResourceID == "" || p.URL == "" {
		return false
	}
	for _, dir := range p.SparsePaths {
		if !fs.ValidPath(dir) || dir == "." || strings.ContainsAny(dir, "\\\r\n\x00") || strings.Contains("/"+dir+"/", "/.git/") {
			return false
		}
	}
	if projectCommit(p.Ref) {
		return p.Commit == ""
	}
	if p.Commit != "" && !projectCommit(p.Commit) {
		return false
	}
	return p.Ref != "HEAD" && !strings.HasPrefix(p.Ref, "-") &&
		!strings.HasPrefix(p.Ref, "refs/") && ValidateGitRef(p.Ref) == nil
}

func (p ProjectCheckout) Pinned() bool {
	return p.Grant() && projectCommit(p.Base())
}

// A fresh grant may acquire a commit once. Retries must keep that commit.
func (p ProjectCheckout) Accepts(bound ProjectCheckout) bool {
	if !bound.Pinned() {
		return false
	}
	if p.Commit == "" {
		bound.Commit = ""
	}
	return p.Equal(bound)
}

func (p ProjectCheckout) Equal(other ProjectCheckout) bool {
	return p.ProjectID == other.ProjectID && p.ResourceID == other.ResourceID && p.URL == other.URL &&
		p.Ref == other.Ref && p.Commit == other.Commit && slices.Equal(p.SparsePaths, other.SparsePaths)
}

// Git cone mode includes files in the root and in each ancestor of a
// selected directory, along with the entire selected subtree.
func (p ProjectCheckout) IncludesFile(name string) bool {
	dir := path.Dir(name)
	if len(p.SparsePaths) == 0 || dir == "." {
		return true
	}
	for _, selected := range p.SparsePaths {
		if dir == selected || strings.HasPrefix(dir, selected+"/") || strings.HasPrefix(selected, dir+"/") {
			return true
		}
	}
	return false
}

// Receivers verify the original blob, or the absence of a newly created
// text file, against the pinned Git tree.
type ProjectHandoff struct {
	Checkout ProjectCheckout `json:"checkout"`
	Files    []ProjectEdit   `json:"files,omitempty"`
}
type ProjectEdit struct {
	Path     string `json:"path"`
	BaseBlob string `json:"base_blob"`
	Created  bool   `json:"created,omitempty"`
	Content  []byte `json:"content"`
}

// ErrProjectFileAbsent means a permitted draft path was absent both from
// the pinned tree and on disk. Generic filesystem failures do not qualify.
var ErrProjectFileAbsent = errors.New("project file not found")

const MaxProjectEditBytes = 256 << 10

func (edit ProjectEdit) validText() bool {
	name := edit.Path
	if !fs.ValidPath(name) || len(name) > 512 || strings.ContainsAny(name, "\\:\r\n\x00") ||
		len(name)+len(edit.Content) > MaxProjectEditBytes || !utf8.Valid(edit.Content) || strings.IndexByte(string(edit.Content), 0) >= 0 {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") || strings.TrimSpace(part) != part {
			return false
		}
	}
	if edit.Created {
		return edit.BaseBlob == ""
	}
	return projectCommit(edit.BaseBlob)
}

func (edit ProjectEdit) editable() bool {
	switch strings.ToLower(path.Ext(edit.Path)) {
	case ".go", ".rs", ".py", ".r", ".js", ".jsx", ".ts", ".tsx", ".css", ".html", ".md", ".txt", ".java", ".cpp", ".c", ".h", ".swift", ".sql", ".rb", ".sh":
		return true
	}
	return false
}

// Readable permits tracked build inputs without allowing them in a handoff.
// The caller must still verify the content against the pinned checkout.
func (edit ProjectEdit) Readable() bool {
	if !edit.validText() {
		return false
	}
	if edit.editable() {
		return true
	}
	if edit.Created {
		return false
	}
	switch path.Base(edit.Path) {
	case "Makefile", "go.mod", "go.sum", "package.json", "pyproject.toml", "Cargo.toml":
		return true
	}
	return path.Ext(edit.Path) == ".awk"
}

func (h *ProjectHandoff) Valid() bool {
	if h == nil || !h.Checkout.Pinned() || len(h.Files) > 64 {
		return false
	}
	seen := map[string]bool{}
	remaining := MaxProjectEditBytes
	for _, edit := range h.Files {
		remaining -= len(edit.Path) + len(edit.Content)
		if remaining < 0 || seen[edit.Path] || !edit.validText() || !edit.editable() || !h.Checkout.IncludesFile(edit.Path) {
			return false
		}
		seen[edit.Path] = true
	}
	return true
}

// Digest binds the writer receipt to the exact ordered edits and resource.
func (h *ProjectHandoff) Digest() string {
	if !h.Valid() {
		return ""
	}
	data, err := json.Marshal(h)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}
