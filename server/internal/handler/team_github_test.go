package handler

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/testutil"
)

type personalGrantStub struct {
	connected []teamrepos.GitHubRegistration
	exchanges int
	verifier  string
}

func (s *personalGrantStub) Registrations() []teamrepos.GitHubRegistration { return s.connected }
func (s *personalGrantStub) ConnectPersonal(_ context.Context, r teamrepos.GitHubRegistration, code, verifier string) error {
	s.exchanges++
	s.verifier = verifier
	if code != "fixture" {
		return teamrepos.ErrDenied
	}
	s.connected = []teamrepos.GitHubRegistration{r}
	return nil
}
func (s *personalGrantStub) Disconnect(context.Context, teamrepos.GitHubRegistration) error {
	s.connected = nil
	return nil
}

func TestTeamGitHubOAuthState(t *testing.T) {
	c := &personalConnection{}
	ctx := t.Context()
	session := teamrepos.Actor{User: "alice", Workspace: "ws", Session: "one"}
	now := time.Now()
	old, _, _ := c.begin(session, now)
	token, challenge, err := c.begin(session, now)
	if err != nil || token == old || challenge == "" {
		t.Fatal("invalid challenges")
	}
	exchange := func(context.Context, string) error { return nil }
	other := session
	other.Session = "two"
	if c.finish(ctx, other, token, now, exchange) == nil || c.finish(ctx, session, old, now, exchange) == nil {
		t.Fatal("accepted foreign or superseded state")
	}
	var wg sync.WaitGroup
	accepted := make(chan bool, 8)
	for range 8 {
		wg.Go(func() {
			err := c.finish(ctx, session, token, now, func(_ context.Context, verifier string) error {
				digest := sha256.Sum256([]byte(verifier))
				if base64.RawURLEncoding.EncodeToString(digest[:]) != challenge {
					t.Error("proof key mismatch")
				}
				return nil
			})
			if err == nil {
				accepted <- true
			}
		})
	}
	wg.Wait()
	if len(accepted) != 1 {
		t.Fatal("state must be used exactly once", len(accepted))
	}
	token, _, _ = c.begin(session, now)
	if c.finish(ctx, session, token, now.Add(11*time.Minute), exchange) == nil {
		t.Fatal("expired state")
	}
	token, _, _ = c.begin(session, now)
	if c.finish(ctx, session, token, now, func(context.Context, string) error { return teamrepos.ErrUnavailable }) == nil || c.finish(ctx, session, token, now, exchange) == nil {
		t.Fatal("uncertain exchange replayed")
	}
}

func TestTeamGitHubOAuthManagement(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	owner := createPlainMember(t, uuid.NewString()+"@multica.test")
	peer := createWorkspaceAdmin(t, uuid.NewString()+"@multica.test")
	old := testHandler.TeamRepos
	t.Cleanup(func() { testHandler.TeamRepos = old })
	grants := new(personalGrantStub)
	scope := teamrepos.Scope{Workspace: testWorkspaceID, Source: teamrepos.Personal, AccountID: 11, InstallationID: 1}
	registration := teamrepos.GitHubRegistration{Principal: teamrepos.Principal{Scope: scope, User: owner}, AppID: 12, Account: "fixture"}
	a := &TeamRepoAdapter{h: testHandler, service: teamrepos.New(nil, nil)}
	testHandler.TeamRepos = a
	if err := a.EnablePersonalGitHub([]teamrepos.GitHubRegistration{registration}, grants, "client", "https://example.invalid/auth/team-github"); err != nil {
		t.Fatal(err)
	}
	call := func(user, action string, body any, status int, out any) {
		t.Helper()
		r := teamRepoRequestAs(t, user, "1", "", body)
		r = withURLParams(r, "installationId", "1", "action", action)
		if body != nil {
			r.Method = http.MethodPost
		}
		resp := testutil.Call(t, testHandler.TeamGitHubRequest, r).Want(status)
		if out != nil {
			resp.JSON(out)
		}
	}
	withFeatureFlag(t, testHandler, featureflags.TeamRepos, false)
	call(owner, "connect", map[string]string{}, 404, nil)
	withFeatureFlag(t, testHandler, featureflags.TeamRepos, true)
	call(peer, "connect", map[string]string{}, 404, nil)
	var list struct{ Installations []personalInstallation }
	call(peer, "", nil, 200, &list)
	if len(list.Installations) != 0 {
		t.Fatal("private registration exposed")
	}
	connect := func() string {
		var reply struct{ URL string }
		call(owner, "connect", map[string]string{}, 200, &reply)
		u, e := url.Parse(reply.URL)
		if e != nil || u.Host != "github.com" || u.Query().Get("code_challenge_method") != "S256" {
			t.Fatal("invalid authorization URL")
		}
		return u.Query().Get("state")
	}
	body := map[string]string{"state": connect(), "code": "fixture"}
	call(peer, "complete", body, 404, nil)
	call(owner, "complete", body, 204, nil)
	call(owner, "complete", body, 409, nil)
	call(owner, "", nil, 200, &list)
	if len(list.Installations) != 1 || !list.Installations[0].Connected || grants.exchanges != 1 {
		t.Fatal("incorrect personal connection")
	}
	body["state"] = connect()
	call(owner, "disconnect", map[string]string{}, 204, nil)
	call(owner, "complete", body, 409, nil)
	if len(grants.connected) != 0 || grants.exchanges != 1 {
		t.Fatal("disconnect did not invalidate pending state")
	}
}
