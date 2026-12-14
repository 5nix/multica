package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/testutil"
)

const personalCommit = "1111111111111111111111111111111111111111"

type personalRepoRemote struct {
	*repoSettingsProvider
	onBlob func()
}

func (p *personalRepoRemote) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(r.URL.Path, "/repos/sample/First/git/") {
		return p.repoSettingsProvider.RoundTrip(r)
	}
	if r.URL.Host != "api.github.com" || r.Header.Get("Authorization") != "Bearer fixture-user" || r.Method != http.MethodGet {
		p.t.Fatal("wrong personal identity")
	}
	const tree = "2222222222222222222222222222222222222222"
	const blob = "ce013625030ba8dba906f756967f9e9ca394464a"
	var body string
	switch r.URL.Path {
	case "/repos/sample/First/git/commits/" + personalCommit:
		body = `{"sha":"` + personalCommit + `","tree":{"sha":"` + tree + `"}}`
	case "/repos/sample/First/git/trees/" + tree:
		body = `{"sha":"` + tree + `","truncated":false,"tree":[{"type":"blob","mode":"100644","path":"sample","size":6,"sha":"` + blob + `"}]}`
	case "/repos/sample/First/git/blobs/" + blob:
		body = `{"sha":"` + blob + `","size":6,"encoding":"base64","content":"aGVsbG8K"}`
		if p.onBlob != nil {
			p.onBlob()
		}
	default:
		p.t.Fatal("unexpected repository object")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestTeamPersonalRepository(t *testing.T) {
	f := newPersonalFixture(t)
	ctx := t.Context()
	h := testHandler
	withFeatureFlag(t, h, featureflags.TeamRepos, true)
	p := &personalRepoRemote{repoSettingsProvider: &repoSettingsProvider{t: t, status: 200}}
	principal := teamrepos.Principal{Scope: teamrepos.Scope{Workspace: testWorkspaceID, Source: teamrepos.Personal, AccountID: 11, InstallationID: 1}, User: testUserID}
	catalog, err := teamrepos.NewGitHubCatalog([]teamrepos.GitHubRegistration{{Principal: principal, Account: "sample", AppID: 7}}, p, p)
	if err != nil {
		t.Fatal(err)
	}
	old := h.TeamRepos
	if err = h.OpenTeamRepoCatalog(catalog, t.TempDir()+"/policies"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.TeamRepos.Close(); h.TeamRepos = old })
	run, err := h.OpenPersonalRun(ctx, f.claim, f.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	call := func(user string, body any) *testutil.Response {
		t.Helper()
		req := teamRepoRequestAs(t, user, "1", "?repository_id=101", body)
		chi.RouteContext(req.Context()).URLParams.Add("taskId", f.claim.Task)
		return testutil.Call(t, h.TeamRepoTasks, req)
	}
	options := func(selected bool) string {
		t.Helper()
		var out struct{ Tasks []fileTaskOption }
		call(testUserID, nil).Want(200).JSON(&out)
		if len(out.Tasks) != 1 || out.Tasks[0].ID != f.claim.Task || out.Tasks[0].Selected != selected {
			t.Fatal("wrong grant")
		}
		return out.Tasks[0].Version
	}
	change := func(v string, selected bool) *testutil.Response {
		t.Helper()
		return call(testUserID, map[string]any{"expected_user_id": testUserID, "version": v, "selected": selected})
	}
	deny := func() {
		t.Helper()
		if b, err := run.ReadRepositoryFile(ctx, 1, 101, personalCommit, "sample"); err == nil || len(b) != 0 {
			t.Fatal("personal contents returned after loss of consent")
		}
	}
	other, _ := createEphemeralMember(t, testWorkspaceID, "other-repository-user", "member")
	call(other, nil).Want(404)
	call(testUserID, nil).Want(404)
	if p.calls != 0 {
		t.Fatal("ineligible request contacted provider")
	}
	settings := func(version int, ids []int) {
		t.Helper()
		req := teamRepoRequestAs(t, testUserID, "1", "", map[string]any{"version": version, "change": "select", "ids": ids})
		testutil.Call(t, h.TeamRepoRequest, req).Want(204)
	}
	settings(0, []int{101})
	deny()
	v := options(false)
	change(v, true).Want(204)
	change(v, true).Want(409)
	if b, err := run.ReadRepositoryFile(ctx, 1, 101, personalCommit, "sample"); err != nil || string(b) != "hello\n" {
		t.Fatalf("repository read failed: %v", err)
	}
	v = options(true)
	p.onBlob = func() {
		p.onBlob = nil
		change(v, false).Want(204)
		change(options(false), true).Want(204)
	}
	deny()
	settings(1, []int{})
	deny()
	settings(2, []int{101})
	deny()
	change(options(false), true).Want(204)
	if err := h.TeamRepos.service.ChangeGrant(principal, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	deny()
	change(options(false), true).Want(204)
	v = options(true)
	p.status = 503
	count := p.calls
	change(v, false).Want(204)
	if p.calls != count {
		t.Fatal("withdrawing consent made a provider request")
	}
	change(options(false), true).Want(503)
	p.status = 200
	deny()
	for _, changeDuringRead := range []string{"none", "remote", "policy"} {
		change(options(false), true).Want(204)
		err := run.WithResources(ctx, func(child context.Context, reader PersonalResources) error {
			data, err := reader.ReadRepositoryFile(child, 1, 101, personalCommit, "sample")
			if err != nil || string(data) != "hello\n" {
				t.Fatal("input was not delivered before change", err)
			}
			switch changeDuringRead {
			case "remote":
				p.status = 503
			case "policy":
				settings(3, []int{})
				settings(4, []int{101})
			}
			return nil
		})
		p.status = 200
		if changeDuringRead == "none" {
			if err != nil {
				t.Fatal("unchanged read failed", err)
			}
			change(options(true), false).Want(204)
		} else {
			if err == nil {
				t.Error("completed after repository authorization changed", changeDuringRead)
			}
			deny()
		}
	}
}
