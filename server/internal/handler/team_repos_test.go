package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func teamRepoCatalog(ws, owner string) []byte {
	return []byte(fmt.Sprintf(`{"installations":[
 {"workspace_id":%q,"owner_id":%q,"account_id":11,"id":1,"account":"personal-example","source":"personal","installation_all":true,"repositories":[{"id":101,"name":"First"},{"id":102,"name":"Second"}]},
 {"workspace_id":%q,"account_id":22,"id":2,"account":"org-example","source":"organization","installation_all":false,"repositories":[{"id":201,"name":"Shared"}]}
 ]}`, ws, owner, ws))
}

func TestTeamReposManagement(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	owner := createPlainMember(t, uuid.NewString()+"@multica.test")
	admin := createWorkspaceAdmin(t, uuid.NewString()+"@multica.test")
	old := testHandler.TeamRepos
	dir := t.TempDir() + "/policies"
	t.Cleanup(func() { testHandler.TeamRepos.Close(); testHandler.TeamRepos = old })
	if err := testHandler.OpenTeamRepos(teamRepoCatalog(testWorkspaceID, owner), dir); err != nil {
		t.Fatal(err)
	}
	const base = "/api/team/v1/repositories"
	request := func(user, id, query string, body any) *http.Request {
		t.Helper()
		method, path := "GET", base
		if body != nil {
			method = "PUT"
		}
		if id != "" {
			path += "/" + id
		}
		r := withURLParam(newRequestAs(user, method, path+query, body), "installationId", id)
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": user, "sid": "example", "exp": time.Now().Add(time.Hour).Unix()}).SignedString(auth.JWTSecret())
		if err != nil {
			t.Fatal(err)
		}
		r.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: token})
		return r
	}
	call := func(r *http.Request) *testutil.Response {
		t.Helper()
		return testutil.Call(t, testHandler.TeamRepoRequest, r)
	}
	settings := func(user string) []repoSettings {
		t.Helper()
		var out struct {
			Installations []repoSettings `json:"installations"`
		}
		resp := call(request(user, "", "", nil)).Want(200)
		if !strings.Contains(resp.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("cacheable response")
		}
		resp.JSON(&out)
		if out.Installations == nil {
			t.Fatal("missing installations")
		}
		return out.Installations
	}
	withFeatureFlag(t, testHandler, featureflags.TeamRepos, false)
	call(request(owner, "", "", nil)).Want(404)
	withFeatureFlag(t, testHandler, featureflags.TeamRepos, true)
	if list := settings(owner); len(list) != 1 || list[0].ID != 1 || !list[0].InstallationAll || list[0].Selected == nil || list[0].All {
		t.Fatal(list)
	}
	if list := settings(admin); len(list) != 1 || list[0].ID != 2 || list[0].InstallationAll {
		t.Fatal(list)
	}
	call(request(admin, "1", "", nil)).Want(404)
	call(request(owner, "2", "", nil)).Want(404)
	call(request(owner, "1", "?cursor=-1", nil)).Want(400)
	var page struct {
		Repositories []teamrepos.Candidate `json:"repositories"`
	}
	call(request(owner, "1", "?q=SeCon", nil)).Want(200).JSON(&page)
	if len(page.Repositories) != 1 || page.Repositories[0].ID != 102 {
		t.Fatal(page)
	}
	selectFirst := map[string]any{"version": 0, "change": "select", "ids": []int{101}}
	enable := map[string]any{"version": 1, "change": "enable"}
	call(request(admin, "1", "", selectFirst)).Want(404)
	call(request(owner, "2", "", selectFirst)).Want(404)
	call(request(admin, "2", "", selectFirst)).Want(404)
	call(request(owner, "1", "", map[string]any{"version": 0, "change": "select", "ids": []int{201}})).Want(404)
	call(request(owner, "1", "", map[string]any{"version": 0, "change": "enable", "account_id": 22})).Want(400)
	call(request(owner, "1", "", map[string]any{"change": "enable"})).Want(400)
	call(request(owner, "1", "", selectFirst)).Want(204)
	call(request(owner, "1", "", selectFirst)).Want(409)
	call(request(owner, "1", "", enable)).Want(204)
	if err := testHandler.TeamRepos.Close(); err != nil {
		t.Fatal(err)
	}
	if err := testHandler.OpenTeamRepos(teamRepoCatalog(testWorkspaceID, owner), dir); err != nil {
		t.Fatal(err)
	}
	call(request(owner, "1", "", enable)).Want(409)
	if s := settings(owner)[0]; !s.All || s.Version != 2 {
		t.Fatal(s)
	}
	call(request(owner, "1", "", map[string]any{"version": 2, "change": "disable"})).Want(204)
	if s := settings(owner)[0]; s.All || s.Version != 3 || !slices.Equal(s.Selected, []int64{101}) {
		t.Fatal(s)
	}
	call(request(admin, "2", "", map[string]any{"version": 0, "change": "select", "ids": []int{201}})).Want(204)
	var conflict struct {
		Reason string `json:"reason_code"`
	}
	call(request(admin, "2", "", enable)).Want(409).JSON(&conflict)
	if conflict.Reason != "github_installation_expansion_required" {
		t.Fatal(conflict)
	}
	if s := settings(testUserID)[0]; s.All || s.Version != 1 || !slices.Equal(s.Selected, []int64{201}) {
		t.Fatal(s)
	}

	other := dbfx.Workspace(t, "other", "team-repos-"+uuid.NewString()[:8])
	dbfx.Member(t, other, owner, "admin")
	r := request(owner, "1", "", nil)
	member, err := testHandler.getWorkspaceMember(r.Context(), owner, other)
	if err != nil {
		t.Fatal(err)
	}
	call(r.WithContext(middleware.SetMemberContext(r.Context(), other, member))).Want(404)
	r.Header.Set("X-Workspace-ID", other)
	call(r).Want(404)
	r.Header.Del("X-Workspace-ID")
	call(r).Want(400)
	r = request(owner, "1", "", nil)
	call(r.WithContext(middleware.WithPersonalAccessToken(r.Context(), middleware.PATAuth{UserID: owner}))).Want(403)
	r.Header.Set("X-Actor-Source", "task_token")
	call(r).Want(403)
	r.Header.Del("X-Actor-Source")
	r.Header.Set("X-User-ID", admin)
	call(r).Want(403)
	call(newRequestAs(owner, "GET", base, nil)).Want(403)

	a := testHandler.TeamRepos
	scope := teamrepos.Scope{Workspace: testWorkspaceID, Source: teamrepos.Organization, AccountID: 22, InstallationID: 2}
	actor := teamrepos.Actor{Workspace: testWorkspaceID, User: admin, Session: "first"}
	ctx := context.WithValue(t.Context(), repoSessionKey{}, actor)
	token, err := a.service.Begin(ctx, scope, 1, teamrepos.Enable, nil)
	if !errors.Is(err, teamrepos.ErrExpand) || token == "" {
		t.Fatal("missing expansion challenge")
	}
	actor.Session = "second"
	if err = a.service.Finish(context.WithValue(ctx, repoSessionKey{}, actor), scope, token, true); !errors.Is(err, teamrepos.ErrStale) {
		t.Fatal(err)
	}
	if err = a.service.Finish(ctx, scope, token, false); err != nil {
		t.Fatal(err)
	}
	if err = a.service.Finish(ctx, scope, token, true); !errors.Is(err, teamrepos.ErrStale) {
		t.Fatal(err)
	}
	token, err = a.service.Begin(ctx, scope, 1, teamrepos.Select, nil)
	if err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, "UPDATE member SET role='member' WHERE workspace_id=$1 AND user_id=$2", testWorkspaceID, admin)
	if err = a.service.Finish(ctx, scope, token, true); !errors.Is(err, teamrepos.ErrDenied) {
		t.Fatal(err)
	}
	if len(settings(admin)) != 0 || settings(testUserID)[0].Version != 1 {
		t.Fatal("role change ignored")
	}
	dbfx.Exec(t, "DELETE FROM member WHERE workspace_id=$1 AND user_id=$2", testWorkspaceID, owner)
	call(request(owner, "1", "", nil)).Want(404)
	if _, err = a.Resolve(ctx, teamrepos.Claim{Workspace: testWorkspaceID}, teamrepos.Read); !errors.Is(err, teamrepos.ErrDenied) {
		t.Fatal(err)
	}
}

func TestTeamReposSynthetic(t *testing.T) {
	ws, user := uuid.NewString(), uuid.NewString()
	raw := string(teamRepoCatalog(ws, user))
	for _, pair := range [][2]string{{ws, "bad"}, {user, "bad"}, {`"id":2,`, `"id":1,`}, {`"account_id":22`, `"account_id":11`}, {`"id":201`, `"id":101`}, {"personal-example", ""}, {`"source":"personal"`, `"source":"organization"`}} {
		if _, err := teamrepos.NewSynthetic([]byte(strings.Replace(raw, pair[0], pair[1], 1))); err == nil {
			t.Fatal(pair)
		}
	}
	repos := make([]teamrepos.Candidate, 31)
	for i := range repos {
		repos[i] = teamrepos.Candidate{ID: int64(i + 1), Name: fmt.Sprintf("sample-%d", i)}
	}
	data, err := json.Marshal(repos)
	if err != nil {
		t.Fatal(err)
	}
	c, err := teamrepos.NewSynthetic([]byte(strings.Replace(raw, `[{"id":101,"name":"First"},{"id":102,"name":"Second"}]`, string(data), 1)))
	if err != nil {
		t.Fatal(err)
	}
	p := teamrepos.Principal{Scope: teamrepos.Scope{Workspace: ws, AccountID: 11, InstallationID: 1, Source: teamrepos.Personal}, User: user}
	first, next, err := c.Search(t.Context(), p, "sample", "")
	if err != nil || len(first) != 30 || next == "" {
		t.Fatal(err, next, len(first))
	}
	last, next, err := c.Search(t.Context(), p, "sample", next)
	if err != nil || len(last) != 1 || last[0].ID != 31 || next != "" {
		t.Fatal(err, next, last)
	}
	p.AccountID = 22
	if _, _, err = c.Search(t.Context(), p, "", ""); !errors.Is(err, teamrepos.ErrDenied) {
		t.Fatal(err)
	}
	if err = c.Write(t.Context(), teamrepos.Binding{}, teamrepos.Push); !errors.Is(err, teamrepos.ErrDenied) {
		t.Fatal(err)
	}
}
