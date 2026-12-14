package teamrepos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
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
	Login string
	ID    int64
	Type  string
}

type githubInstallation struct {
	ID          int64
	AppID       int64 `json:"app_id"`
	Account     githubAccount
	Selection   string          `json:"repository_selection"`
	Suspended   json.RawMessage `json:"suspended_at"`
	Permissions struct {
		Contents     string
		PullRequests string `json:"pull_requests"`
	}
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
	seen := make(map[int64]bool)
	var match githubInstallation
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
			if !validID(i.ID) || seen[i.ID] {
				return githubInstallation{}, ErrUnavailable
			}
			seen[i.ID] = true
			if i.ID == r.InstallationID {
				match = i
			}
		}
		if !more {
			if match.ID != 0 {
				return match, nil
			}
			return githubInstallation{}, ErrDenied
		}
	}
}

// verify returns the same user token that was checked, or no user token for
// organization requests. App JWTs are only used to read installation metadata.
func (c *GitHubCatalog) verify(ctx context.Context, p Principal) (Installation, string, error) {
	return c.verifyOperation(ctx, p, Read)
}

func (c *GitHubCatalog) verifyOperation(ctx context.Context, p Principal, op Operation) (Installation, string, error) {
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
	if op == Push && i.Permissions.Contents != "write" || op == CreatePR && i.Permissions.PullRequests != "write" {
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

// Issuers that mint a fresh installation credential for every lookup opt
// into cleanup. User tokens and app JWTs have independent lifetimes.
func (c *GitHubCatalog) releaseRead(p Principal, token string) {
	if p.Source == Organization {
		if issuer, ok := c.tokens.(interface{ ReleaseInstallationToken(string) }); ok {
			issuer.ReleaseInstallationToken(token)
		}
	}
}

type githubRepository struct {
	ID          int64
	Name        string
	FullName    string `json:"full_name"`
	Owner       githubAccount
	NodeID      string `json:"node_id"`
	Permissions *struct{ Pull, Push bool }
}

func (r githubRepository) path() string { return "/repos/" + r.FullName }

var ownerSegment = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
var repoSegment = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// A public repository may be visible outside the selected installation.
// Authorization scans every page, even after a match, to reject inconsistent listings.
func (c *GitHubCatalog) walkWithToken(ctx context.Context, p Principal, token string, searchPage int, visit func(githubRepository)) (string, error) {
	path := "/user/installations/" + strconv.FormatInt(p.InstallationID, 10) + "/repositories"
	if p.Source == Organization {
		path = "/installation/repositories"
	}
	seen := make(map[int64]bool)
	names := make(map[string]bool)
	kind := "User"
	if p.Source == Organization {
		kind = "Organization"
	}
	login := ""
	total := -1
	for page := 1; ; page++ {
		var list struct {
			Total        *int `json:"total_count"`
			Repositories []githubRepository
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
			name := strings.ToLower(repo.Name)
			if !validID(repo.ID) || !validID(repo.Owner.ID) || !ownerSegment.MatchString(repo.Owner.Login) || !repoSegment.MatchString(repo.Name) || name == "." || name == ".." || repo.FullName != repo.Owner.Login+"/"+repo.Name || seen[repo.ID] || names[name] {
				return "", ErrUnavailable
			}
			if repo.Owner.ID != p.AccountID || repo.Owner.Type != kind || login != "" && login != repo.Owner.Login {
				return "", ErrDenied
			}
			login = repo.Owner.Login
			seen[repo.ID], names[name] = true, true
			if (searchPage == 0 || page == searchPage) && (repo.Permissions == nil || repo.Permissions.Pull) {
				visit(repo)
			}
		}
		if !more {
			return "", nil
		}
		if page == searchPage {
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
	_, token, err := c.access(ctx, p)
	if err != nil {
		return nil, "", err
	}
	defer c.releaseRead(p, token)
	next, err := c.walkWithToken(ctx, p, token, page, func(r githubRepository) {
		if strings.Contains(strings.ToLower(r.Name), q) {
			repo := Repository{Scope: p.Scope, ID: r.ID, Name: r.Name}
			if p.Source == Personal && r.Permissions != nil && r.Permissions.Pull {
				repo.ProjectURL = "https://github.com/" + r.FullName
			}
			result = append(result, repo)
		}
	})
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
	defer c.releaseRead(p, token)
	r, err := c.repositoryWithToken(ctx, p, id, token)
	if err != nil {
		return Repository{}, err
	}
	return Repository{Scope: p.Scope, ID: r.ID, Name: r.Name}, nil
}

func (c *GitHubCatalog) checkRepository(ctx context.Context, token string, listed githubRepository) (githubRepository, error) {
	var repo githubRepository
	if err := c.get(ctx, listed.path(), token, &repo); err != nil {
		return githubRepository{}, err
	}
	if listed.NodeID != "" && repo.NodeID != listed.NodeID || repo.ID != listed.ID || repo.Owner != listed.Owner || repo.Name != listed.Name || repo.FullName != listed.FullName || repo.Permissions == nil || !repo.Permissions.Pull {
		return githubRepository{}, ErrDenied
	}
	return repo, nil
}

func (c *GitHubCatalog) repositoryWithToken(ctx context.Context, p Principal, id int64, token string) (githubRepository, error) {
	var match githubRepository
	_, err := c.walkWithToken(ctx, p, token, 0, func(r githubRepository) {
		if r.ID == id {
			match = r
		}
	})
	if err != nil {
		return githubRepository{}, err
	}
	if match.ID == 0 {
		return githubRepository{}, ErrDenied
	}
	return c.checkRepository(ctx, token, match)
}

func (c *GitHubCatalog) readableBatch(ctx context.Context, p Principal, ids []int64, skipDenied bool) ([]int64, error) {
	found := make(map[int64]githubRepository, len(ids))
	for _, id := range ids {
		if !validID(id) {
			return nil, ErrDenied
		}
		found[id] = githubRepository{}
	}
	_, token, err := c.access(ctx, p)
	if err != nil {
		return nil, err
	}
	defer c.releaseRead(p, token)
	_, err = c.walkWithToken(ctx, p, token, 0, func(r githubRepository) {
		if _, ok := found[r.ID]; ok {
			found[r.ID] = r
		}
	})
	if err != nil {
		return nil, err
	}
	var result []int64
	for _, id := range ids {
		r := found[id]
		err = ErrDenied
		if r.ID != 0 {
			_, err = c.checkRepository(ctx, token, r)
		}
		if skipDenied && err == ErrDenied {
			continue
		}
		if err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, nil
}
