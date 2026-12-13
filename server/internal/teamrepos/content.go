package teamrepos

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxFileSize = 1 << 20

func validObjectID(id string) bool {
	if len(id) != 40 || strings.ToLower(id) != id || id == "0000000000000000000000000000000000000000" {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func filePath(path string) []string {
	if len(path) > 4096 || !utf8.ValidString(path) || strings.ContainsAny(path, "\\:%?#") || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return nil
	}
	parts := strings.Split(path, "/")
	if len(parts) > 64 {
		return nil
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") || strings.TrimSpace(part) != part || len(part) > 255 {
			return nil
		}
	}
	return parts
}

// ReadFile releases bytes only if the original task still has the same grant.
func (s *Service) ReadFile(ctx context.Context, claim Claim, id int64, commit, path string) ([]byte, error) {
	parts := filePath(path)
	c, ok := s.github.(*GitHubCatalog)
	if !ok || c == nil || !validID(id) || !validObjectID(commit) || parts == nil {
		return nil, ErrDenied
	}
	a, err := s.resolveAuthorization(ctx, claim, id, Read)
	if err != nil {
		return nil, err
	}
	installation, token, err := c.fileAccess(ctx, a)
	if err != nil {
		return nil, err
	}
	if err = s.confirm(ctx, a); err != nil {
		return nil, err
	}
	data, err := c.readBlob(ctx, token, id, commit, parts)
	if err != nil {
		return nil, err
	}
	if err = s.confirm(ctx, a); err != nil {
		return nil, err
	}
	current, _, err := c.fileAccess(ctx, a)
	if err != nil {
		return nil, err
	}
	if current != installation {
		return nil, ErrDenied
	}
	if err = s.confirm(ctx, a); err != nil {
		return nil, err
	}
	return data, nil
}

func (c *GitHubCatalog) fileAccess(ctx context.Context, a authorization) (Installation, string, error) {
	p := a.principal
	i, token, err := c.access(ctx, p)
	if err != nil {
		return Installation{}, "", err
	}
	if a.all && !i.All {
		return Installation{}, "", ErrDenied
	}
	if _, err = c.repositoryWithToken(ctx, p, a.RepositoryID, token); err != nil {
		return Installation{}, "", err
	}
	var repo struct {
		ID          int64
		Owner       githubAccount
		Permissions *struct{ Pull bool }
	}
	if err = c.get(ctx, "/repositories/"+strconv.FormatInt(a.RepositoryID, 10), token, &repo); err != nil {
		return Installation{}, "", err
	}
	kind := "User"
	if p.Source == Organization {
		kind = "Organization"
	}
	if repo.Permissions != nil && !repo.Permissions.Pull {
		return Installation{}, "", ErrDenied
	}
	if repo.ID != a.RepositoryID || repo.Owner.ID != p.AccountID || repo.Owner.Type != kind {
		return Installation{}, "", ErrDenied
	}
	return i, token, nil
}

type treeEntry struct {
	Path, Mode, Type, SHA string
	Size                  *int
}

func (c *GitHubCatalog) readBlob(ctx context.Context, token string, id int64, commit string, parts []string) ([]byte, error) {
	prefix := "/repositories/" + strconv.FormatInt(id, 10) + "/git/"
	var object struct {
		SHA  string
		Tree struct{ SHA string }
	}
	if err := c.get(ctx, prefix+"commits/"+commit, token, &object); err != nil {
		return nil, err
	}
	if object.SHA != commit || !validObjectID(object.Tree.SHA) {
		return nil, ErrUnavailable
	}
	sha := object.Tree.SHA
	var entry *treeEntry
	// The contents endpoint can dereference symlinks. Check every mode in Git instead.
	for index, part := range parts {
		var tree struct {
			SHA       string
			Truncated *bool
			Tree      []treeEntry
		}
		if err := c.get(ctx, prefix+"trees/"+sha, token, &tree); err != nil {
			return nil, err
		}
		if tree.SHA != sha || tree.Truncated == nil || *tree.Truncated || tree.Tree == nil {
			return nil, ErrUnavailable
		}
		entry = nil
		for j := range tree.Tree {
			if tree.Tree[j].Path == part {
				if entry != nil {
					return nil, ErrUnavailable
				}
				entry = &tree.Tree[j]
			}
		}
		if entry == nil || !validObjectID(entry.SHA) {
			return nil, ErrDenied
		}
		if index < len(parts)-1 && (entry.Type != "tree" || entry.Mode != "040000") {
			return nil, ErrDenied
		}
		sha = entry.SHA
	}
	if entry.Type != "blob" || (entry.Mode != "100644" && entry.Mode != "100755") || entry.Size == nil || *entry.Size < 0 || *entry.Size > maxFileSize {
		return nil, ErrDenied
	}
	var blob struct {
		SHA, Encoding string
		Size          *int
		Content       *string
	}
	if err := c.get(ctx, prefix+"blobs/"+sha, token, &blob); err != nil {
		return nil, err
	}
	if blob.SHA != sha || blob.Encoding != "base64" || blob.Size == nil || *blob.Size != *entry.Size || blob.Content == nil {
		return nil, ErrUnavailable
	}
	encoded := strings.ReplaceAll(*blob.Content, "\n", "")
	if len(encoded) != base64.StdEncoding.EncodedLen(*blob.Size) {
		return nil, ErrUnavailable
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(data) != *blob.Size {
		return nil, ErrUnavailable
	}
	// Git hashes the object header and payload together.
	h := sha1.New()
	h.Write([]byte("blob " + strconv.Itoa(len(data)) + "\x00"))
	h.Write(data)
	if hex.EncodeToString(h.Sum(nil)) != sha {
		return nil, ErrUnavailable
	}
	return data, nil
}
