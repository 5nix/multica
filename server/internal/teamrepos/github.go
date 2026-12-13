package teamrepos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Catalog exposes trusted server registrations to the settings handler.
type Catalog interface {
	GitHub
	IDs() []int64
	Manager(Actor, int64) (Actor, Scope, string, bool)
}

// GitHubRegistration is supplied by trusted configuration, never a request.
// Account is a display label only. Personal registrations require the local
// owner in Principal.User. Organization registrations require explicit approval.
type GitHubRegistration struct {
	Principal
	AppID                int64
	Account              string
	OrganizationApproved bool
}

// GitHubTokens must check that the exact registration is still authorized on
// each lookup. InstallationToken must be issued for this installation only.
// Return ErrDenied only for permanent revocation. Other errors are redacted.
type GitHubTokens interface {
	UserToken(context.Context, GitHubRegistration) (string, error)
	AppJWT(context.Context, GitHubRegistration) (string, error)
	InstallationToken(context.Context, GitHubRegistration) (string, error)
}

var ErrUnavailable = errors.New("repository provider unavailable")

type GitHubCatalog struct {
	entries map[int64]GitHubRegistration
	order   []int64
	tokens  GitHubTokens
	client  *http.Client
}

// NewGitHubCatalog snapshots the trusted directory. Pass nil for the direct
// HTTPS transport. A supplied transport is trusted with credentials.
func NewGitHubCatalog(directory []GitHubRegistration, tokens GitHubTokens, transport http.RoundTripper) (*GitHubCatalog, error) {
	if tokens == nil {
		return nil, ErrDenied
	}
	if transport == nil {
		transport = &http.Transport{ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second}
	}
	c := &GitHubCatalog{entries: make(map[int64]GitHubRegistration), tokens: tokens, client: &http.Client{
		Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for _, r := range directory {
		if !validUUID(r.Workspace) || !validID(r.AppID) || !validID(r.AccountID) || !validID(r.InstallationID) || strings.TrimSpace(r.Account) == "" || c.entries[r.InstallationID].AppID != 0 {
			return nil, ErrDenied
		}
		switch r.Source {
		case Personal:
			if !validUUID(r.User) || r.OrganizationApproved {
				return nil, ErrDenied
			}
		case Organization:
			if r.User != "" || !r.OrganizationApproved {
				return nil, ErrDenied
			}
		default:
			return nil, ErrDenied
		}
		c.entries[r.InstallationID] = r
		c.order = append(c.order, r.InstallationID)
	}
	return c, nil
}

func (c *GitHubCatalog) IDs() []int64 { return append([]int64(nil), c.order...) }

func (c *GitHubCatalog) Manager(a Actor, id int64) (Actor, Scope, string, bool) {
	r, ok := c.entries[id]
	if r.Source == Personal {
		a.GitHubID = r.AccountID
	}
	p, _, err := principalFor(r.Scope, a, true)
	if !ok || err != nil || p != r.Principal {
		return Actor{}, Scope{}, "", false
	}
	return a, p.Scope, r.Account, true
}

func (c *GitHubCatalog) get(ctx context.Context, path, token string, dst any) error {
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return ErrUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com"+path, nil)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	res, err := c.client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer res.Body.Close()
	// A credential failure, rate limit or partial response cannot prove that
	// an individual repository has disappeared from the installation.
	if res.StatusCode != http.StatusOK {
		return ErrUnavailable
	}
	const limit = 8 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) > limit || !unambiguousJSON(data) || json.Unmarshal(data, dst) != nil {
		return ErrUnavailable
	}
	return nil
}

// encoding/json otherwise merges duplicate fields, including case variants.
func unambiguousJSON(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var value func(int) bool
	value = func(depth int) bool {
		if depth > 64 {
			return false
		}
		tok, err := d.Token()
		if err != nil {
			return false
		}
		switch tok {
		case json.Delim('{'):
			keys := make(map[string]bool)
			for d.More() {
				k, err := d.Token()
				key, ok := k.(string)
				if err != nil || !ok {
					return false
				}
				key = strings.ToUpper(key)
				if keys[key] || !value(depth+1) {
					return false
				}
				keys[key] = true
			}
		case json.Delim('['):
			for d.More() {
				if !value(depth + 1) {
					return false
				}
			}
		default:
			return true
		}
		_, err = d.Token()
		return err == nil
	}
	return value(0)
}

type githubAccount struct {
	ID   int64
	Type string
}

type githubInstallation struct {
	ID          int64
	AppID       int64 `json:"app_id"`
	Account     githubAccount
	Selection   string          `json:"repository_selection"`
	Suspended   json.RawMessage `json:"suspended_at"`
	Permissions struct{ Contents string }
}

func tokenError(err error) error {
	if errors.Is(err, ErrDenied) {
		return ErrDenied
	}
	return ErrUnavailable
}

const pageSize = 100
const maxPages = 1000

func paged(path string, page int) string { return path + "?per_page=100&page=" + strconv.Itoa(page) }

// Do not infer removal from a truncated page or changing pagination totals.
func checkPage(total *int, n, page int) (bool, error) {
	if total == nil || *total < 0 || *total > pageSize*maxPages || n != min(pageSize, *total-(page-1)*pageSize) {
		return false, ErrUnavailable
	}
	return *total > page*pageSize, nil
}

func (c *GitHubCatalog) personalInstallation(ctx context.Context, r GitHubRegistration, token string) (githubInstallation, error) {
	var user githubAccount
	if err := c.get(ctx, "/user", token, &user); err != nil {
		return githubInstallation{}, err
	}
	if !validID(user.ID) || user.Type == "" {
		return githubInstallation{}, ErrUnavailable
	}
	if user.ID != r.AccountID || user.Type != "User" {
		return githubInstallation{}, ErrDenied
	}
	total := -1
	for page := 1; ; page++ {
		var list struct {
			Total         *int `json:"total_count"`
			Installations []githubInstallation
		}
		if err := c.get(ctx, paged("/user/installations", page), token, &list); err != nil {
			return githubInstallation{}, err
		}
		more, err := checkPage(list.Total, len(list.Installations), page)
		if err != nil || list.Installations == nil || total >= 0 && total != *list.Total {
			return githubInstallation{}, ErrUnavailable
		}
		total = *list.Total
		for _, i := range list.Installations {
			if !validID(i.ID) {
				return githubInstallation{}, ErrUnavailable
			}
			if i.ID == r.InstallationID {
				return i, nil
			}
		}
		if !more {
			return githubInstallation{}, ErrDenied
		}
	}
}

// verify returns the same user token that was checked, or no user token for
// organization requests. App JWTs are only used to read installation metadata.
func (c *GitHubCatalog) verify(ctx context.Context, p Principal) (Installation, string, error) {
	r, ok := c.entries[p.InstallationID]
	if !ok || p != r.Principal {
		return Installation{}, "", ErrDenied
	}
	var i githubInstallation
	var userToken string
	var err error
	kind := "User"
	if p.Source == Personal {
		userToken, err = c.tokens.UserToken(ctx, r)
		if err != nil {
			return Installation{}, "", tokenError(err)
		}
		i, err = c.personalInstallation(ctx, r, userToken)
	} else {
		kind = "Organization"
		jwt, e := c.tokens.AppJWT(ctx, r)
		if e != nil {
			return Installation{}, "", tokenError(e)
		}
		err = c.get(ctx, "/app/installations/"+strconv.FormatInt(p.InstallationID, 10), jwt, &i)
	}
	if err != nil {
		return Installation{}, "", err
	}
	if i.ID == 0 || i.AppID == 0 || i.Account.ID == 0 || i.Account.Type == "" || i.Suspended == nil || (i.Selection != "all" && i.Selection != "selected") {
		return Installation{}, "", ErrUnavailable
	}
	if i.ID != p.InstallationID || i.AppID != r.AppID || i.Account.ID != p.AccountID || i.Account.Type != kind || string(i.Suspended) != "null" || (i.Permissions.Contents != "read" && i.Permissions.Contents != "write") {
		return Installation{}, "", ErrDenied
	}
	return Installation{Scope: p.Scope, Active: true, All: i.Selection == "all"}, userToken, nil
}

func (c *GitHubCatalog) Installation(ctx context.Context, p Principal) (Installation, error) {
	i, _, err := c.verify(ctx, p)
	return i, err
}

func (*GitHubCatalog) Write(context.Context, Binding, Operation) error { return ErrDenied }

func (c *GitHubCatalog) access(ctx context.Context, p Principal) (Installation, string, error) {
	i, token, err := c.verify(ctx, p)
	if err != nil {
		return Installation{}, "", err
	}
	if p.Source == Organization {
		token, err = c.tokens.InstallationToken(ctx, c.entries[p.InstallationID])
		if err != nil {
			return Installation{}, "", tokenError(err)
		}
	}
	return i, token, nil
}

func (c *GitHubCatalog) walk(ctx context.Context, p Principal, page int, visit func(Repository), done func() bool) (string, error) {
	_, token, err := c.access(ctx, p)
	if err != nil {
		return "", err
	}
	return c.walkWithToken(ctx, p, token, page, visit, done)
}

// A public repository may be visible outside the selected installation.
func (c *GitHubCatalog) walkWithToken(ctx context.Context, p Principal, token string, page int, visit func(Repository), done func() bool) (string, error) {
	path := "/user/installations/" + strconv.FormatInt(p.InstallationID, 10) + "/repositories"
	if p.Source == Organization {
		path = "/installation/repositories"
	}
	seen := make(map[int64]bool)
	total := -1
	for ; ; page++ {
		var list struct {
			Total        *int `json:"total_count"`
			Repositories []struct {
				ID    int64
				Name  string
				Owner githubAccount
			}
		}
		if err := c.get(ctx, paged(path, page), token, &list); err != nil {
			return "", err
		}
		more, err := checkPage(list.Total, len(list.Repositories), page)
		if err != nil || list.Repositories == nil || total >= 0 && total != *list.Total {
			return "", ErrUnavailable
		}
		total = *list.Total
		for _, repo := range list.Repositories {
			if !validID(repo.ID) || !validID(repo.Owner.ID) || strings.TrimSpace(repo.Name) == "" || seen[repo.ID] {
				return "", ErrUnavailable
			}
			if repo.Owner.ID != p.AccountID {
				return "", ErrDenied
			}
			seen[repo.ID] = true
			visit(Repository{Scope: p.Scope, ID: repo.ID, Name: repo.Name})
		}
		if !more {
			return "", nil
		}
		if done() {
			return strconv.Itoa(page + 1), nil
		}
	}
}

func (c *GitHubCatalog) Search(ctx context.Context, p Principal, q, cursor string) ([]Repository, string, error) {
	page := 1
	if cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err != nil || n < 2 || n > maxPages || strconv.Itoa(n) != cursor {
			return nil, "", ErrCursor
		}
		page = n
	}
	q = strings.ToLower(strings.TrimSpace(q))
	var result []Repository
	next, err := c.walk(ctx, p, page, func(r Repository) {
		if strings.Contains(strings.ToLower(r.Name), q) {
			result = append(result, r)
		}
	}, func() bool { return true })
	if err != nil {
		return nil, "", err
	}
	return result, next, nil
}

func (c *GitHubCatalog) Repository(ctx context.Context, p Principal, id int64, op Operation) (Repository, error) {
	if op != Read || !validID(id) {
		return Repository{}, ErrDenied
	}
	_, token, err := c.access(ctx, p)
	if err != nil {
		return Repository{}, err
	}
	return c.repositoryWithToken(ctx, p, id, token)
}

func (c *GitHubCatalog) repositoryWithToken(ctx context.Context, p Principal, id int64, token string) (Repository, error) {
	var match Repository
	_, err := c.walkWithToken(ctx, p, token, 1, func(r Repository) {
		if r.ID == id {
			match = r
		}
	}, func() bool { return match.ID != 0 })
	if err != nil {
		return Repository{}, err
	}
	if match.ID == 0 {
		return Repository{}, ErrDenied
	}
	return match, nil
}

func (c *GitHubCatalog) readableBatch(ctx context.Context, p Principal, ids []int64, skipDenied bool) ([]int64, error) {
	found := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if !validID(id) {
			return nil, ErrDenied
		}
		found[id] = false
	}
	remaining := len(found)
	_, err := c.walk(ctx, p, 1, func(r Repository) {
		if _, ok := found[r.ID]; ok {
			found[r.ID] = true
			remaining--
		}
	}, func() bool { return remaining == 0 })
	if err != nil {
		return nil, err
	}
	if remaining != 0 && !skipDenied {
		return nil, ErrDenied
	}
	var result []int64
	for _, id := range ids {
		if found[id] {
			result = append(result, id)
		}
	}
	return result, nil
}
