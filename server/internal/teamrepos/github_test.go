package teamrepos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNarrowedInstallationInvalidatesAll(t *testing.T) {
	f := setup()
	f.install.All = true
	f.change(t, 0, Enable)
	f.install.All = false
	f.binding.RepositoryID = 2
	want(t, f.CheckRead(t.Context(), f.binding.Claim, 2), ErrDenied)
}

type githubStub struct {
	t                                      *testing.T
	user, installation, org, repos, second string
	detail, secondInstall                  string
	status                                 int
	tokenErr                               error
	requests                               int
}

func (s *githubStub) UserToken(_ context.Context, r GitHubRegistration) (string, error) {
	if r.Source != Personal || r.User == "" {
		s.t.Fatal("wrong user binding")
	}
	return "fixture-user", s.tokenErr
}
func (s *githubStub) AppJWT(_ context.Context, r GitHubRegistration) (string, error) {
	if r.Source != Organization || !r.OrganizationApproved {
		s.t.Fatal("unexpected app access")
	}
	return "fixture-app", nil
}
func (s *githubStub) InstallationToken(_ context.Context, r GitHubRegistration) (string, error) {
	if r.Source != Organization || r.InstallationID != 20 {
		s.t.Fatal("unexpected installation access")
	}
	return "fixture-install", nil
}

func (s *githubStub) RoundTrip(r *http.Request) (*http.Response, error) {
	s.requests++
	if r.Method != "GET" || r.URL.Scheme != "https" || r.URL.Host != "api.github.com" || r.URL.User != nil {
		s.t.Fatal("unsafe request")
	}
	token, body, status := "fixture-user", "", 200
	switch r.URL.RequestURI() {
	case "/user":
		body = s.user
	case "/user/installations?per_page=100&page=1":
		body = s.installation
	case "/user/installations?per_page=100&page=2":
		body = s.secondInstall
	case "/repos/alice/First":
		body = s.detail
	case "/repos/alice/Second":
		body = repoJSON(3, "Second")
	case "/repos/alice/Added":
		body = repoJSON(101, "Added")
	case "/repos/acme/Shared":
		token, body = "fixture-install", sharedRepo
	case "/user/installations/10/repositories?per_page=100&page=1":
		body = s.repos
		status = s.status
	case "/user/installations/10/repositories?per_page=100&page=2":
		body = s.second
	case "/app/installations/20":
		token, body = "fixture-app", s.org
	case "/installation/repositories?per_page=100&page=1":
		token, body = "fixture-install", `{"total_count":1,"repositories":[`+sharedRepo+`]}`
	default:
		s.t.Fatalf("unexpected route %s", r.URL.Path)
	}
	if r.Header.Get("Authorization") != "Bearer "+token {
		s.t.Fatal("wrong credential")
	}
	if status < 0 {
		return nil, errors.New("fixture-user")
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Location": {"https://example.invalid/"}}}, nil
}

const sharedRepo = `{"id":42,"name":"Shared","full_name":"acme/Shared","owner":{"id":2,"type":"Organization","login":"acme"},"permissions":{"pull":true}}`

func repoJSON(id int64, name string) string {
	return fmt.Sprintf(`{"id":%d,"name":"%s","full_name":"alice/%s","owner":{"login":"alice","type":"User","id":1},"permissions":{"pull":true}}`, id, name, name)
}

func githubFixture(t *testing.T) (*GitHubCatalog, *githubStub, GitHubRegistration, GitHubRegistration) {
	t.Helper()
	const ws = "11111111-1111-4111-8111-111111111111"
	personal := GitHubRegistration{Principal: Principal{Scope{ws, Personal, 1, 10}, "22222222-2222-4222-8222-222222222222"}, AppID: 5, Account: "sample"}
	org := GitHubRegistration{Principal: Principal{Scope: Scope{ws, Organization, 2, 20}}, AppID: 6, Account: "team", OrganizationApproved: true}
	s := &githubStub{t: t, user: `{"id":1,"type":"User"}`, status: 200, detail: repoJSON(2, "First"),
		installation: `{"total_count":1,"installations":[{"id":10,"app_id":5,"account":{"id":1,"type":"User"},"repository_selection":"all","suspended_at":null,"permissions":{"contents":"read"}}]}`,
		org:          `{"id":20,"app_id":6,"account":{"id":2,"type":"Organization"},"repository_selection":"selected","suspended_at":null,"permissions":{"contents":"write"}}`,
		repos:        `{"total_count":2,"repositories":[` + repoJSON(2, "First") + `,` + repoJSON(3, "Second") + `]}`}
	c, err := NewGitHubCatalog([]GitHubRegistration{personal, org}, s, s)
	want(t, err, nil)
	return c, s, personal, org
}

func TestGitHubTrust(t *testing.T) {
	ctx := t.Context()
	c, s, p, o := githubFixture(t)
	a := Actor{Workspace: p.Workspace, User: p.User, Session: "session", Member: true}
	if _, _, _, ok := c.Manager(a, o.InstallationID); ok {
		t.Fatal("member managed organization")
	}
	a.Admin = true
	if _, _, _, ok := c.Manager(a, o.InstallationID); !ok {
		t.Fatal("admin denied")
	}
	a.User = "another"
	if _, _, _, ok := c.Manager(a, p.InstallationID); ok {
		t.Fatal("other owner")
	}
	other := p.Principal
	other.User = a.User
	_, err := c.Installation(ctx, other)
	want(t, err, ErrDenied)
	want(t, c.Write(ctx, Binding{}, Push), ErrDenied)
	_, err = c.Repository(ctx, p.Principal, 2, Push)
	want(t, err, ErrDenied)
	if s.requests != 0 {
		t.Fatal("unexpected remote access")
	}
	repo, err := c.Repository(ctx, o.Principal, 42, Read)
	want(t, err, nil)
	if repo.Name != "Shared" || repo.Scope != o.Scope {
		t.Fatal(repo)
	}
	o.OrganizationApproved = false
	_, err = NewGitHubCatalog([]GitHubRegistration{o}, s, s)
	want(t, err, ErrDenied)
	_, err = NewGitHubCatalog([]GitHubRegistration{p, p}, s, s)
	want(t, err, ErrDenied)
	for _, change := range [][2]string{{`"id":10`, `"id":12`}, {`"id":1,`, `"id":9,`}, {`"app_id":5`, `"app_id":6`}, {"User", "Organization"}, {"null", `"suspended"`}, {"read", "none"}} {
		orig := s.installation
		s.installation = strings.Replace(orig, change[0], change[1], 1)
		_, _, err = c.Search(ctx, p.Principal, "", "")
		want(t, err, ErrDenied)
		s.installation = orig
	}
	s.repos = strings.ReplaceAll(s.repos, `"id":1}`, `"id":2}`)
	_, err = c.Repository(ctx, p.Principal, 2, Read)
	want(t, err, ErrDenied)
	s.user = `{"id":2,"type":"User"}`
	before := s.requests
	_, err = c.Repository(ctx, p.Principal, 2, Read)
	want(t, err, ErrDenied)
	if s.requests != before+1 {
		t.Fatal("personal failure tried a second identity")
	}
}

func TestGitHubPages(t *testing.T) {
	ctx := t.Context()
	c, s, p, _ := githubFixture(t)
	var rows []string
	for i := 1; i <= 100; i++ {
		rows = append(rows, repoJSON(int64(i), fmt.Sprintf("sample%d", i)))
	}
	s.repos = `{"total_count":101,"repositories":[` + strings.Join(rows, ",") + `]}`
	s.second = `{"total_count":101,"repositories":[` + repoJSON(101, "Added") + `]}`
	first, next, err := c.Search(ctx, p.Principal, "ADD", "")
	want(t, err, nil)
	if len(first) != 0 || next != "2" {
		t.Fatal(first, next)
	}
	last, next, err := c.Search(ctx, p.Principal, "ADD", next)
	want(t, err, nil)
	if len(last) != 1 || last[0].ID != 101 || last[0].ProjectURL != "https://github.com/alice/Added" || next != "" {
		t.Fatal(last, next)
	}
	_, _, err = c.Search(ctx, p.Principal, "", "02")
	want(t, err, ErrCursor)
	_, err = c.Repository(ctx, p.Principal, 101, Read)
	want(t, err, nil)
	_, err = c.Repository(ctx, p.Principal, 102, Read)
	want(t, err, ErrDenied)
	s.second = `{"total_count":101,"repositories":[` + repoJSON(1, "Added") + `]}`
	_, err = c.Repository(ctx, p.Principal, 1, Read)
	want(t, err, ErrUnavailable)
	_, err = c.readableBatch(ctx, p.Principal, []int64{1}, false)
	want(t, err, ErrUnavailable)
	_, _, err = c.Search(ctx, p.Principal, "", "2")
	want(t, err, ErrUnavailable)
	s.second = `{"total_count":101,"repositories":[` + repoJSON(101, "Sample1") + `]}`
	_, err = c.Repository(ctx, p.Principal, 1, Read)
	want(t, err, ErrUnavailable)
	s.second = `{"total_count":100,"repositories":[]}`
	_, err = c.Repository(ctx, p.Principal, 101, Read)
	want(t, err, ErrUnavailable)
}

func TestGitHubPolicyRestartAndFailures(t *testing.T) {
	ctx := t.Context()
	c, s, p, _ := githubFixture(t)
	f := setup()
	f.actor.User, f.actor.Workspace = p.User, p.Workspace
	f.install.Scope = p.Scope
	dir := filepath.Join(t.TempDir(), "state")
	open := func() {
		service, err := NewLocal(f, c, dir)
		want(t, err, nil)
		f.Service = service
		t.Cleanup(func() { want(t, service.Close(), nil) })
	}
	open()
	f.change(t, 0, Select, 2, 3)
	f.change(t, 1, Enable)
	want(t, f.Close(), nil)
	raw, err := os.ReadFile(filepath.Join(dir, stateName))
	want(t, err, nil)
	if strings.Contains(string(raw), "fixture-user") || strings.Contains(string(raw), "First") {
		t.Fatal("stored private material")
	}
	open()
	f.verify(t, 2, true, 2, 3)
	fail := func() {
		token, err := f.Begin(ctx, p.Scope, 2, Disable, nil)
		want(t, err, nil)
		want(t, f.Finish(ctx, p.Scope, token, true), ErrUnavailable)
		v := f.snapshot(p.Principal)
		if !v.All || v.Version != 2 || !slices.Equal(v.Selected, []int64{2, 3}) {
			t.Fatal(v)
		}
	}
	for _, code := range []int{-1, 302, 401, 403, 404, 429, 500} {
		s.status = code
		fail()
	}
	s.status = 200
	s.repos = `{"total_count":2,"repositories":[]}`
	fail()
	s.repos = `{"total_count":1,"repositories":[` + repoJSON(2, "First") + `]}`
	s.tokenErr = errors.New("fixture-user")
	_, err = c.Installation(ctx, p.Principal)
	if err != ErrUnavailable {
		t.Fatal("token error leaked")
	}
	s.tokenErr = nil
	s.installation = strings.Replace(s.installation, `"all"`, `"selected"`, 1)
	f.change(t, 2, Disable)
	f.verify(t, 3, false, 2)
	token, err := f.Begin(ctx, p.Scope, 3, Enable, nil)
	want(t, err, ErrExpand)
	want(t, f.Finish(ctx, p.Scope, token, false), nil)
	f.verify(t, 3, false, 2)
}

func TestGitHubMalformedResponses(t *testing.T) {
	c, s, p, _ := githubFixture(t)
	for _, body := range []string{"", "null", "{}", `{"id":1}`, `{"id":1,"type":"User"}{}`} {
		s.user = body
		_, err := c.Installation(t.Context(), p.Principal)
		want(t, err, ErrUnavailable)
	}
	s.user = `{"id":1,"type":"User"}`
	for _, body := range []string{`{"total_count":0}`, `{"total_count":1,"installations":[{}]}`, `{"installations":[]}`} {
		s.installation = body
		_, err := c.Installation(t.Context(), p.Principal)
		want(t, err, ErrUnavailable)
	}
}

func TestGitHubRepoIdentity(t *testing.T) {
	for name, change := range map[string]func(*githubStub){
		"reuse":          func(s *githubStub) { s.detail = repoJSON(4, "First") },
		"renamed":        func(s *githubStub) { s.detail = repoJSON(2, "Renamed") },
		"no pull":        func(s *githubStub) { s.detail = strings.Replace(s.detail, "true", "false", 1) },
		"list no pull":   func(s *githubStub) { s.repos = strings.Replace(s.repos, "true", "false", 1) },
		"path":           func(s *githubStub) { s.repos = strings.ReplaceAll(s.repos, "First", "../other") },
		"owner":          func(s *githubStub) { s.repos = strings.ReplaceAll(s.repos, "alice", "a%2fb") },
		"duplicate name": func(s *githubStub) { s.repos = strings.ReplaceAll(s.repos, "Second", "first") },
	} {
		t.Run(name, func(t *testing.T) {
			c, s, p, _ := githubFixture(t)
			change(s)
			if ids, err := c.readableBatch(t.Context(), p.Principal, []int64{2}, false); err == nil || ids != nil {
				t.Fatal("unverified selection accepted")
			}
			if repo, err := c.Repository(t.Context(), p.Principal, 2, Read); err == nil || repo.ID != 0 {
				t.Fatal("unverified repository accepted")
			}
		})
	}
}

func TestGitHubDuplicateInstallation(t *testing.T) {
	c, s, p, _ := githubFixture(t)
	var rows []string
	for i := 1; i <= 99; i++ {
		rows = append(rows, fmt.Sprintf(`{"id":%d}`, 100+i))
	}
	s.installation = strings.Replace(strings.Replace(s.installation, "count\":1", "count\":101", 1), "]}", ","+strings.Join(rows, ",")+"]}", 1)
	s.secondInstall = `{"total_count":101,"installations":[{"id":10}]}`
	_, err := c.Installation(t.Context(), p.Principal)
	want(t, err, ErrUnavailable)
}
