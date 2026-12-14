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

const DaemonCapabilityProjectAutopilotV1 = "project-autopilot-v1"
const DaemonCapabilityProjectChatV1 = "project-chat-v1"
const DaemonCapabilityProjectMultiV1 = "project-multi-v1"
const DaemonCapabilityClaudeQuotaReleaseV1 = "claude-quota-release-v1"
const DaemonCapabilityProjectHandoffV2 = "project-handoff-v2"
const DaemonCapabilityProjectDirectoriesV1 = "project-directories-v1"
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
	// A multi-repository grant has only ProjectID and these flat, ordered
	// members. Single-repository messages retain their original wire format.
	Repositories []ProjectCheckout `json:"repositories,omitempty"`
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

func (p ProjectCheckout) Members() []ProjectCheckout {
	if len(p.Repositories) == 0 {
		return []ProjectCheckout{p}
	}
	return p.Repositories
}

func (p ProjectCheckout) Sparse() bool {
	return slices.ContainsFunc(p.Members(), func(r ProjectCheckout) bool { return len(r.SparsePaths) > 0 })
}

func (p ProjectCheckout) NeedsBranch() bool {
	return slices.ContainsFunc(p.Members(), func(r ProjectCheckout) bool { return !projectCommit(r.Ref) })
}

func (p ProjectCheckout) Grant() bool {
	if len(p.Repositories) == 0 {
		return p.validRepo()
	}
	if len(p.Repositories) < 2 || p.ResourceID != "" || p.URL != "" || p.Ref != "" || p.Commit != "" || len(p.SparsePaths) > 0 {
		return false
	}
	dirs := map[string]bool{}
	previous := ""
	for _, r := range p.Repositories {
		if len(r.Repositories) > 0 || r.ProjectID != p.ProjectID || r.ResourceID <= previous || !r.validRepo() {
			return false
		}
		dir := strings.ToLower(ProjectRepoDirectory(r.URL))
		if dirs[dir] || strings.HasPrefix(dir, ".") || strings.ContainsAny(dir, "\\/") {
			return false
		}
		dirs[dir] = true
		previous = r.ResourceID
	}
	return true
}

func (p ProjectCheckout) validRepo() bool {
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
	return p.Grant() && !slices.ContainsFunc(p.Members(), func(r ProjectCheckout) bool { return !projectCommit(r.Base()) })
}

// A fresh grant may acquire a commit once. Retries must keep that commit.
func (p ProjectCheckout) Accepts(bound ProjectCheckout) bool {
	if !p.Grant() || !bound.Pinned() {
		return false
	}
	return slices.EqualFunc(p.Members(), bound.Members(), func(a, b ProjectCheckout) bool {
		if a.Commit == "" {
			b.Commit = ""
		}
		return a.sameRepo(b)
	})
}

func (p ProjectCheckout) Equal(other ProjectCheckout) bool {
	return p.sameRepo(other) && slices.EqualFunc(p.Repositories, other.Repositories, ProjectCheckout.sameRepo)
}

func (p ProjectCheckout) sameRepo(other ProjectCheckout) bool {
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
	Plan     ProjectPlan     `json:"plan,omitempty"`
}
type ProjectEdit struct {
	ResourceID string `json:"resource_id,omitempty"`
	Path       string `json:"path"`
	BaseBlob   string `json:"base_blob"`
	Created    bool   `json:"created,omitempty"`
	Content    []byte `json:"content"`
	// Number of trailing parent directories absent from the pinned tree.
	CreatedParents int `json:"created_parents,omitempty"`
}

// ErrProjectFileAbsent means a permitted read path was absent both from
// the pinned tree and on disk. Generic filesystem failures do not qualify.
var ErrProjectFileAbsent = errors.New("project file not found")

const MaxProjectEditBytes = 256 << 10

func (edit ProjectEdit) validText(limit int) bool {
	name := edit.Path
	if !fs.ValidPath(name) || len(name) > 512 || strings.ContainsAny(name, "\\:\r\n\x00") ||
		len(name)+len(edit.Content) > limit || !utf8.Valid(edit.Content) || strings.IndexByte(string(edit.Content), 0) >= 0 {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") || strings.TrimSpace(part) != part {
			return false
		}
	}
	if edit.Created {
		return edit.BaseBlob == "" && edit.CreatedParents >= 0 && edit.CreatedParents <= strings.Count(name, "/")
	}
	return edit.CreatedParents == 0 && projectCommit(edit.BaseBlob)
}

func (edit ProjectEdit) editable() bool {
	switch strings.ToLower(path.Ext(edit.Path)) {
	case ".go", ".rs", ".py", ".r", ".js", ".jsx", ".ts", ".tsx", ".css", ".html", ".md", ".txt", ".java", ".cpp", ".c", ".h", ".swift", ".sql", ".rb", ".sh":
		return true
	}
	return false
}

// ReadLimit bounds local reads before allocation. Dependency locks can be
// much larger than the total edit budget, but never enter a handoff.
func (edit ProjectEdit) ReadLimit() int {
	switch path.Base(edit.Path) {
	case "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock",
		"go.sum", "go.work.sum", "Cargo.lock", "uv.lock", "poetry.lock", "Pipfile.lock":
		return 4 << 20
	case "Makefile", "go.mod", "go.work", "package.json", "pnpm-workspace.yaml", "pyproject.toml", "Cargo.toml", "Pipfile":
		return MaxProjectEditBytes
	}
	if edit.editable() || path.Ext(edit.Path) == ".awk" {
		return MaxProjectEditBytes
	}
	return 0
}

// Readable permits tracked build inputs without allowing them in a handoff.
// The caller must still verify the content against the pinned checkout.
func (edit ProjectEdit) Readable() bool {
	return edit.validText(edit.ReadLimit()) && (!edit.Created || edit.editable())
}

// CanReportAbsence allows probing optional build inputs. The caller must
// first confirm the path is absent from both the pinned tree and disk.
func (edit ProjectEdit) CanReportAbsence() bool {
	return edit.Created && len(edit.Content) == 0 && edit.validText(edit.ReadLimit())
}

func (h *ProjectHandoff) NeedsDirectories() bool {
	return slices.ContainsFunc(h.Files, func(edit ProjectEdit) bool { return edit.CreatedParents > 0 })
}

func (h *ProjectHandoff) Valid() bool {
	if h == nil || !h.Checkout.Pinned() || len(h.Files) > 64 || !h.Plan.Valid() {
		return false
	}
	repos := map[string]ProjectCheckout{}
	if len(h.Checkout.Repositories) == 0 {
		repos[""] = h.Checkout
	} else {
		for _, repo := range h.Checkout.Repositories {
			repos[repo.ResourceID] = repo
		}
	}
	type location struct{ resource, path string }
	seen := map[location]bool{}
	remaining := MaxProjectEditBytes
	for _, edit := range h.Files {
		repo, ok := repos[edit.ResourceID]
		key := location{edit.ResourceID, edit.Path}
		remaining -= len(edit.Path) + len(edit.Content)
		if !ok || remaining < 0 || seen[key] || !edit.validText(MaxProjectEditBytes) || !edit.editable() || !repo.IncludesFile(edit.Path) {
			return false
		}
		seen[key] = true
	}
	for key := range seen {
		for parent := path.Dir(key.path); parent != "."; parent = path.Dir(parent) {
			if seen[location{key.resource, parent}] {
				return false
			}
		}
	}
	return true
}

// ForRepository removes the wire-level resource identifier before handing
// files to the editor for just this checkout.
func (h *ProjectHandoff) ForRepository(repo ProjectCheckout) ProjectHandoff {
	if len(h.Checkout.Repositories) == 0 {
		return *h
	}
	part := ProjectHandoff{Checkout: repo}
	for _, edit := range h.Files {
		if edit.ResourceID == repo.ResourceID {
			edit.ResourceID = ""
			part.Files = append(part.Files, edit)
		}
	}
	return part
}

// Digest binds the writer receipt to the checkout, ordered edits and reported plan.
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

// ProjectRepoDirectory extracts a short directory name from a git remote URL.
// e.g. "https://github.com/org/my-repo.git" → "my-repo"
func ProjectRepoDirectory(url string) string {
	url = strings.TrimRight(url, "/")
	url = strings.TrimSuffix(url, ".git")

	if i := strings.LastIndex(url, "/"); i >= 0 {
		url = url[i+1:]
	}
	if i := strings.LastIndex(url, ":"); i >= 0 {
		url = url[i+1:]
		if j := strings.LastIndex(url, "/"); j >= 0 {
			url = url[j+1:]
		}
	}

	name := strings.TrimSpace(url)
	if name == "" {
		return "repo"
	}
	return name
}
