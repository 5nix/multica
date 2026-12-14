package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"path"
	"strings"
	"unicode/utf8"
)

const DaemonCapabilityProjectHandoffV1 = "project-handoff-v1"

// ProjectCheckout identifies a single immutable project resource. A branch
// name or an equivalent replacement resource cannot stand in for this grant.
type ProjectCheckout struct {
	ProjectID  string `json:"project_id"`
	ResourceID string `json:"resource_id"`
	URL        string `json:"url"`
	Ref        string `json:"ref"`
}

func (p ProjectCheckout) Pinned() bool {
	_, err := hex.DecodeString(p.Ref)
	return len(p.Ref) == 40 && err == nil && p.Ref == strings.ToLower(p.Ref) && p.ProjectID != "" && p.ResourceID != "" && p.URL != ""
}

// Only previously tracked text files may cross the task boundary. Receivers
// verify membership and the original blob against the pinned Git tree.
type ProjectHandoff struct {
	Checkout ProjectCheckout `json:"checkout"`
	Files    []ProjectEdit   `json:"files,omitempty"`
}
type ProjectEdit struct {
	Path     string `json:"path"`
	BaseBlob string `json:"base_blob"`
	Content  []byte `json:"content"`
}

const MaxProjectEditBytes = 256 << 10

func (h *ProjectHandoff) Valid() bool {
	if h == nil || !h.Checkout.Pinned() || len(h.Files) > 64 {
		return false
	}
	seen := map[string]bool{}
	remaining := MaxProjectEditBytes
	for _, edit := range h.Files {
		name := edit.Path
		remaining -= len(name) + len(edit.Content)
		if remaining < 0 || !fs.ValidPath(name) || len(name) > 512 || strings.ContainsAny(name, "\\:\r\n\x00") ||
			seen[name] || len(edit.BaseBlob) != 40 || !utf8.Valid(edit.Content) || strings.IndexByte(string(edit.Content), 0) >= 0 {
			return false
		}
		if _, err := hex.DecodeString(edit.BaseBlob); err != nil {
			return false
		}
		seen[name] = true
		for _, part := range strings.Split(name, "/") {
			if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") || strings.TrimSpace(part) != part {
				return false
			}
		}
		switch strings.ToLower(path.Ext(name)) {
		case ".go", ".rs", ".py", ".r", ".js", ".jsx", ".ts", ".tsx", ".css", ".html", ".md", ".txt", ".java", ".cpp", ".c", ".h", ".swift", ".sql", ".rb", ".sh":
		default:
			return false
		}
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
