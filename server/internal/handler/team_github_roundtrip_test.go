package handler

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamgithub"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

type teamOAuthTransport struct {
	repoSettingsProvider
	challenge              string
	exchanges, revocations int
}

func (p *teamOAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.Method + " " + r.URL.String() {
	case "POST https://github.com/login/oauth/access_token":
		p.exchanges++
		if err := r.ParseForm(); err != nil {
			p.t.Fatal(err)
		}
		hash := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(hash[:]) != p.challenge || r.Form.Get("code") != "sample" || r.Form.Get("redirect_uri") != "https://example.invalid/auth/team-github" {
			p.t.Fatal("authorization binding mismatch")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"token_type":"bearer","access_token":"fixture-user","refresh_token":"fixture-refresh","expires_in":3600,"refresh_token_expires_in":100000}`))}, nil
	case "DELETE https://api.github.com/applications/client-1/token":
		p.revocations++
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	default:
		return p.repoSettingsProvider.RoundTrip(r)
	}
}

func TestTeamGitHubSettingsRoundTrip(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	owner := createPlainMember(t, uuid.NewString()+"@multica.test")
	peer := createWorkspaceAdmin(t, uuid.NewString()+"@multica.test")
	withFeatureFlag(t, testHandler, featureflags.TeamRepos, true)
	box, err := secretbox.New(make([]byte, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	p := &teamOAuthTransport{repoSettingsProvider: repoSettingsProvider{t: t, status: 200}}
	cfg := teamgithub.Config{Directory: filepath.Join(dir, "private"), Box: box, PersonalAppID: 7, ClientID: "client-1", ClientSecret: "sample-secret", RedirectURI: "https://example.invalid/auth/team-github", Transport: p}
	scope := teamrepos.Scope{Workspace: testWorkspaceID, Source: teamrepos.Personal, AccountID: 11, InstallationID: 1}
	directory := []teamrepos.GitHubRegistration{{Principal: teamrepos.Principal{Scope: scope, User: owner}, AppID: 7, Account: "sample"}}
	old := testHandler.TeamRepos
	t.Cleanup(func() { testHandler.TeamRepos = old })
	open := func(t *testing.T) {
		grants, err := teamgithub.Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := grants.Close(); err != nil {
				t.Error(err)
			}
		})
		catalog, err := teamrepos.NewGitHubCatalog(directory, grants, p)
		if err != nil {
			t.Fatal(err)
		}
		if err = testHandler.OpenTeamRepoCatalog(catalog, filepath.Join(dir, "policies")); err != nil {
			t.Fatal(err)
		}
		adapter := testHandler.TeamRepos
		t.Cleanup(func() {
			if err := adapter.Close(); err != nil {
				t.Error(err)
			}
		})
		if err = adapter.EnablePersonalGitHub(directory, grants, cfg.ClientID, cfg.RedirectURI); err != nil {
			t.Fatal(err)
		}
	}
	request := func(t *testing.T, action string, body any) *testutil.Response {
		r := withURLParams(teamRepoRequestAs(t, owner, "1", "", body), "installationId", "1", "action", action)
		r.Method = http.MethodPost
		return testutil.Call(t, testHandler.TeamGitHubRequest, r)
	}
	settings := func(t *testing.T, user string, body any) *testutil.Response {
		return testutil.Call(t, testHandler.TeamRepoRequest, teamRepoRequestAs(t, user, "1", "", body))
	}
	t.Run("connect and select", func(t *testing.T) {
		open(t)
		settings(t, owner, nil).Want(404)
		var start struct{ URL string }
		request(t, "connect", struct{}{}).Want(200).JSON(&start)
		u, err := url.Parse(start.URL)
		if err != nil {
			t.Fatal(err)
		}
		p.challenge = u.Query().Get("code_challenge")
		completion := map[string]string{"state": u.Query().Get("state"), "code": "sample"}
		request(t, "complete", completion).Want(204)
		request(t, "complete", completion).Want(409)
		settings(t, peer, nil).Want(404)
		settings(t, owner, map[string]any{"version": 0, "change": "select", "ids": []int{101}}).Want(204)
	})
	t.Run("restart and disconnect", func(t *testing.T) {
		open(t)
		var result struct{ Installations []repoSettings }
		testutil.Call(t, testHandler.TeamRepoRequest, teamRepoRequestAs(t, owner, "", "", nil)).Want(200).JSON(&result)
		if len(result.Installations) != 1 || len(result.Installations[0].Selected) != 1 || result.Installations[0].Selected[0] != 101 {
			t.Fatal("lost selection")
		}
		request(t, "disconnect", struct{}{}).Want(204)
		request(t, "disconnect", struct{}{}).Want(204)
		settings(t, owner, nil).Want(404)
	})
	t.Run("restart after revocation", func(t *testing.T) {
		open(t)
		settings(t, owner, nil).Want(404)
		if p.exchanges != 1 || p.revocations != 1 {
			t.Fatal("replayed an external operation")
		}
	})
}
