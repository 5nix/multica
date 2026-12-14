package teamgithub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamrepos"
)

func writeFixture(t *testing.T) (*provider, *Service) {
	t.Helper()
	p := fixture(t, true)
	s := p.open()
	if err := s.RegisterOrganization(t.Context(), org); err != nil {
		t.Fatal(err)
	}
	return p, s
}

func writeResponse(p *provider, permissions string) string {
	return fmt.Sprintf(`{"token":"synthetic-write","expires_at":%q,"repository_selection":"selected","repositories":[{"id":7,"owner":{"id":2,"type":"Organization"}}],"permissions":%s}`, p.now.Add(time.Hour).Format(time.RFC3339), permissions)
}

func TestWriteInstallationTokenScope(t *testing.T) {
	p, s := writeFixture(t)
	for _, tc := range []struct {
		op          teamrepos.Operation
		permissions string
	}{
		{teamrepos.Push, `{"contents":"write"}`},
		{teamrepos.CreatePR, `{"contents":"read","pull_requests":"write"}`},
	} {
		before := p.calls.Load()
		p.intercept = func(req *http.Request) (*http.Response, error) {
			var got, want map[string]any
			if req.Method != "POST" || req.URL.String() != "https://api.github.com/app/installations/22/access_tokens" || !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") ||
				json.NewDecoder(req.Body).Decode(&got) != nil || json.Unmarshal([]byte(`{"repository_ids":[7],"permissions":`+tc.permissions+`}`), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("incorrect installation request")
			}
			return reply(201, writeResponse(p, `{"metadata":"read",`+tc.permissions[1:])), nil
		}
		if token, err := s.WriteInstallationToken(t.Context(), org, 7, tc.op); err != nil || token != "synthetic-write" || p.calls.Load() != before+1 {
			t.Fatal(tc.op, err)
		}
	}
	p.intercept = nil
	if token, err := s.InstallationToken(t.Context(), org); err != nil || token != "short-installation" {
		t.Fatal("read scope changed", err)
	}
}

func TestWriteInstallationTokenDeniedBeforeMint(t *testing.T) {
	p, s := writeFixture(t)
	connect(t, s)
	stale, unapproved := org, org
	stale.AccountID++
	unapproved.OrganizationApproved = false
	before := p.calls.Load()
	for _, tc := range []struct {
		r  teamrepos.GitHubRegistration
		id int64
		op teamrepos.Operation
	}{
		{personal, 7, teamrepos.Push}, {stale, 7, teamrepos.Push}, {unapproved, 7, teamrepos.Push},
		{org, -1, teamrepos.Push}, {org, 0, teamrepos.Push}, {org, 1 << 53, teamrepos.Push}, {org, 7, teamrepos.Read}, {org, 7, "other"},
	} {
		if token, err := s.WriteInstallationToken(t.Context(), tc.r, tc.id, tc.op); token != "" || err != teamrepos.ErrDenied {
			t.Fatal("invalid request accepted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if token, err := s.WriteInstallationToken(ctx, org, 7, teamrepos.Push); token != "" || err != teamrepos.ErrUnavailable || p.calls.Load() != before {
		t.Fatal("invalid or canceled request reached provider")
	}
}

func TestWriteInstallationTokenRejectResponse(t *testing.T) {
	p, s := writeFixture(t)
	valid := writeResponse(p, `{"contents":"write"}`)
	for _, tc := range []struct{ from, to string }{
		{"selected", "all"}, {"repository_selection", "missing"}, {"repositories", "missing"},
		{`"id":7`, `"id":8`}, {`"id":2`, `"id":3`}, {"Organization", "User"},
		{`[{`, `[{"id":8},{`}, {"synthetic-write", "bad token"},
		{p.now.Add(time.Hour).Format(time.RFC3339), p.now.Format(time.RFC3339)},
		{p.now.Add(time.Hour).Format(time.RFC3339), p.now.Add(2 * time.Hour).Format(time.RFC3339)},
		{`"write"`, `"read"`}, {`"write"`, `"write","metadata":"write"`},
		{`"write"`, `"write","issues":"read"`}, {`"write"`, `"write","pull_requests":"write"`},
	} {
		body := strings.Replace(valid, tc.from, tc.to, 1)
		p.intercept = func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodDelete {
				checkInstallationRelease(t, req)
				return reply(204, ""), nil
			}
			return reply(201, body), nil
		}
		if token, err := s.WriteInstallationToken(t.Context(), org, 7, teamrepos.Push); token != "" || err != teamrepos.ErrUnavailable {
			t.Fatal("unsafe response accepted", tc)
		}
	}
	for _, permissions := range []string{`{"contents":"read"}`, `{"contents":"write","pull_requests":"write"}`, `{"pull_requests":"write"}`} {
		p.intercept = func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodDelete {
				checkInstallationRelease(t, req)
				return reply(204, ""), nil
			}
			return reply(201, writeResponse(p, permissions)), nil
		}
		if token, err := s.WriteInstallationToken(t.Context(), org, 7, teamrepos.CreatePR); token != "" || err != teamrepos.ErrUnavailable {
			t.Fatal("incorrect PR permissions accepted")
		}
	}
}

func TestWriteInstallationTokenInterrupted(t *testing.T) {
	for _, action := range []string{"cancel", "disconnect", "reconnect"} {
		t.Run(action, func(t *testing.T) {
			p, s := writeFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started, resume := make(chan struct{}), make(chan struct{})
			releases := 0
			p.intercept = func(req *http.Request) (*http.Response, error) {
				if req.Method == "DELETE" {
					checkInstallationRelease(t, req)
					releases++
					return reply(204, ""), nil
				}
				if req.Method != "POST" {
					return nil, nil
				}
				close(started)
				<-resume
				return reply(201, writeResponse(p, `{"contents":"write"}`)), nil
			}
			type result struct {
				token string
				err   error
			}
			done := make(chan result, 1)
			go func() {
				token, err := s.WriteInstallationToken(ctx, org, 7, teamrepos.Push)
				done <- result{token, err}
			}()
			select {
			case <-started:
			case <-done:
				t.Fatal("mint never started")
			}
			want := teamrepos.ErrDenied
			if action == "cancel" {
				cancel()
				want = teamrepos.ErrUnavailable
			} else {
				if err := s.Disconnect(t.Context(), org); err != nil {
					t.Fatal(err)
				}
				if action == "reconnect" {
					if err := s.RegisterOrganization(t.Context(), org); err != nil {
						t.Fatal(err)
					}
				}
			}
			close(resume)
			if got := <-done; got.token != "" || got.err != want {
				t.Fatal("interrupted mint returned credential or wrong error", got.err)
			}
			if releases != 1 {
				t.Fatalf("interrupted grant releases: %d", releases)
			}
		})
	}
}

func TestPullRequestInspectionScope(t *testing.T) {
	p, s := writeFixture(t)
	for _, level := range []string{"read", "write"} {
		p.intercept = func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodDelete {
				checkInstallationRelease(t, req)
				return reply(204, ""), nil
			}
			var got installationGrant
			if json.NewDecoder(req.Body).Decode(&got) != nil || !reflect.DeepEqual(got, installationGrant{RepositoryIDs: []int64{7}, Permissions: map[string]string{"contents": "read", "pull_requests": "read"}}) {
				t.Fatal("inspection scope")
			}
			return reply(201, writeResponse(p, `{"contents":"read","pull_requests":"`+level+`"}`)), nil
		}
		tok, err := s.PullRequestReadToken(t.Context(), org, 7)
		if level == "read" && (err != nil || tok == "") || level == "write" && (err == nil || tok != "") {
			t.Fatal(level, err)
		}
	}
}

func checkInstallationRelease(t *testing.T, req *http.Request) {
	t.Helper()
	if req.Method != http.MethodDelete || req.URL.String() != "https://api.github.com/installation/token" ||
		req.Header.Get("Authorization") != "Bearer synthetic-write" || req.Body != nil {
		t.Error("unexpected installation release request")
	}
	if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 5*time.Second || req.Context().Err() != nil {
		t.Error("release needs a live, bounded context")
	}
}

func TestRefusedWriteGrantReleased(t *testing.T) {
	p, s := writeFixture(t)
	releases := 0
	p.intercept = func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodDelete {
			checkInstallationRelease(t, req)
			releases++
			return reply(503, ""), nil
		}
		return reply(201, writeResponse(p, `{"contents":"write","issues":"write"}`)), nil
	}
	if token, err := s.WriteInstallationToken(t.Context(), org, 7, teamrepos.Push); token != "" || err != teamrepos.ErrUnavailable || releases != 1 {
		t.Fatalf("rejected grant releases: %d, error: %v", releases, err)
	}
}

func TestMalformedInstallationGrantReleased(t *testing.T) {
	p, s := writeFixture(t)
	for _, body := range []string{
		`{"token":"synthetic-write","permissions":{"contents":"write","unexpected":{}}}`,
		`{"token":"synthetic-write","repositories":"invalid"}`,
		`{"expires_at":"invalid","token":"synthetic-write"}`,
	} {
		releases := 0
		p.intercept = func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodDelete {
				checkInstallationRelease(t, req)
				releases++
				return reply(204, ""), nil
			}
			return reply(201, body), nil
		}
		if token, err := s.WriteInstallationToken(t.Context(), org, 7, teamrepos.Push); token != "" || err != teamrepos.ErrUnavailable || releases != 1 {
			t.Errorf("malformed grant releases: %d, error: %v", releases, err)
		}
	}
}
