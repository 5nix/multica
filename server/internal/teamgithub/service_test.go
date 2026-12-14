package teamgithub

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

const (
	workspace       = "00000000-0000-4000-8000-000000000001"
	user            = "00000000-0000-4000-8000-000000000002"
	verifier        = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	personalInstall = `{"id":11,"app_id":101,"account":{"id":1,"type":"User"},"permissions":{"contents":"read"},"repository_selection":"all","suspended_at":null}`
	orgInstall      = `{"id":22,"app_id":202,"account":{"id":2,"type":"Organization"},"permissions":{"contents":"write"},"repository_selection":"selected","suspended_at":null}`
)

var personal = teamrepos.GitHubRegistration{Principal: teamrepos.Principal{Scope: teamrepos.Scope{Workspace: workspace, Source: teamrepos.Personal, AccountID: 1, InstallationID: 11}, User: user}, AppID: 101, Account: "PrivateAccount"}
var org = teamrepos.GitHubRegistration{Principal: teamrepos.Principal{Scope: teamrepos.Scope{Workspace: workspace, Source: teamrepos.Organization, AccountID: 2, InstallationID: 22}}, AppID: 202, Account: "TeamAccount", OrganizationApproved: true}

type provider struct {
	t                                       *testing.T
	cfg                                     Config
	now                                     time.Time
	key                                     *rsa.PrivateKey
	refresh, mint, revoked, calls, released atomic.Int32
	intercept                               func(*http.Request) (*http.Response, error)
}

func fixture(t *testing.T, organization bool) *provider {
	t.Helper()
	b := make([]byte, 32)
	rand.Read(b)
	box, err := secretbox.New(b)
	if err != nil {
		t.Fatal(err)
	}
	p := &provider{t: t, now: time.Now().Truncate(time.Second)}
	p.cfg = Config{Directory: filepath.Join(t.TempDir(), "private"), Box: box, PersonalAppID: 101, ClientID: "client-1", ClientSecret: "synthetic-secret", RedirectURI: "https://example.invalid/callback", Transport: p}
	if organization {
		p.key, err = rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		p.cfg.OrganizationAppID = 202
		p.cfg.OrganizationPrivateKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(p.key)})
	}
	return p
}

func (p *provider) open() *Service {
	p.t.Helper()
	s, err := Open(p.cfg)
	if err != nil {
		p.t.Fatal(err)
	}
	s.now = func() time.Time { return p.now }
	p.t.Cleanup(func() {
		if err := s.Close(); err != nil {
			p.t.Error(err)
		}
	})
	return s
}
func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}
func (p *provider) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	if r.URL.Scheme != "https" || r.URL.User != nil || r.URL.Fragment != "" {
		p.t.Error("unsafe endpoint")
		return nil, errors.New("unsafe")
	}
	if p.intercept != nil {
		res, err := p.intercept(r)
		if res != nil || err != nil {
			return res, err
		}
	}
	if r.URL.String() == "https://github.com/login/oauth/access_token" && r.Method == "POST" {
		if r.ParseForm() != nil || r.Form.Get("client_secret") != p.cfg.ClientSecret || r.Form.Get("client_id") != p.cfg.ClientID {
			p.t.Error("invalid exchange")
		}
		n := int32(0)
		if r.Form.Get("grant_type") == "refresh_token" {
			n = p.refresh.Add(1)
			if r.Form.Get("refresh_token") != fmt.Sprintf("refresh-private-%d", n-1) || r.Form.Has("code") {
				p.t.Error("replayed refresh")
			}
		} else if r.Form.Get("code") != "private-code" || r.Form.Get("code_verifier") != verifier || r.Form.Get("redirect_uri") != p.cfg.RedirectURI {
			p.t.Error("wrong code exchange")
		}
		return reply(200, fmt.Sprintf(`{"access_token":"access-private-%d","refresh_token":"refresh-private-%d","token_type":"bearer","expires_in":3600,"refresh_token_expires_in":100000}`, n, n)), nil
	}
	if r.URL.Host != "api.github.com" {
		p.t.Error("unexpected host")
		return nil, errors.New("host")
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(r.URL.Path, "/app/") {
		token, err := jwt.Parse(strings.TrimPrefix(auth, "Bearer "), func(*jwt.Token) (any, error) { return &p.key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer("202"), jwt.WithTimeFunc(func() time.Time { return p.now }), jwt.WithExpirationRequired())
		if err != nil || !token.Valid {
			p.t.Error("invalid app signature")
		}
	} else if strings.HasPrefix(r.URL.Path, "/user") && auth != fmt.Sprintf("Bearer access-private-%d", p.refresh.Load()) {
		p.t.Error("wrong personal credential")
	}
	const teamRepo = `{"id":7,"owner":{"id":2,"login":"TeamAccount","type":"Organization"},"name":"Team","full_name":"TeamAccount/Team","permissions":{"pull":true}}`
	const userRepo = `{"id":8,"owner":{"id":1,"login":"PrivateAccount","type":"User"},"name":"Private","full_name":"PrivateAccount/Private","permissions":{"pull":true}}`
	switch r.Method + " " + r.URL.RequestURI() {
	case "GET /user":
		return reply(200, `{"id":1,"type":"User"}`), nil
	case "GET /user/installations?per_page=100&page=1":
		return reply(200, `{"total_count":1,"installations":[`+personalInstall+`]}`), nil
	case "GET /app/installations/22":
		return reply(200, orgInstall), nil
	case "POST /app/installations/22/access_tokens":
		data, _ := io.ReadAll(r.Body)
		if string(data) != `{"permissions":{"contents":"read"}}` {
			p.t.Error("excess permission request")
		}
		p.mint.Add(1)
		return reply(201, fmt.Sprintf(`{"token":"short-installation","expires_at":%q,"permissions":{"metadata":"read","contents":"read"}}`, p.now.Add(time.Hour).Format(time.RFC3339))), nil
	case "DELETE /installation/token":
		if auth != "Bearer short-installation" {
			p.t.Error("release targeted a user credential")
		}
		p.released.Add(1)
		return reply(204, ""), nil
	case "GET /installation/repositories?per_page=100&page=1":
		if auth != "Bearer short-installation" {
			p.t.Error("wrong organization credential")
		}
		return reply(200, `{"total_count":1,"repositories":[`+teamRepo+`]}`), nil
	case "GET /user/installations/11/repositories?per_page=100&page=1":
		return reply(200, `{"total_count":1,"repositories":[`+userRepo+`]}`), nil
	case "GET /repos/TeamAccount/Team":
		if auth != "Bearer short-installation" {
			p.t.Error("wrong organization credential")
		}
		return reply(200, teamRepo), nil
	case "GET /repos/PrivateAccount/Private":
		if auth != fmt.Sprintf("Bearer access-private-%d", p.refresh.Load()) {
			p.t.Error("wrong personal credential")
		}
		return reply(200, userRepo), nil
	case "DELETE /applications/client-1/token":
		id, secret, ok := r.BasicAuth()
		var body map[string]string
		if !ok || id != p.cfg.ClientID || secret != p.cfg.ClientSecret || json.NewDecoder(r.Body).Decode(&body) != nil || (body["access_token"] != fmt.Sprintf("access-private-%d", p.refresh.Load()) && body["access_token"] != fmt.Sprintf("access-private-%d", p.refresh.Load()-1)) {
			p.t.Error("incorrect revocation")
		}
		p.revoked.Add(1)
		return reply(204, ""), nil
	}
	p.t.Error("unexpected request")
	return nil, errors.New("unexpected")
}
func connect(t *testing.T, s *Service) {
	t.Helper()
	if err := s.ConnectPersonal(t.Context(), personal, "private-code", verifier); err != nil {
		t.Fatal(err)
	}
}
func TestCatalogRestartAndDisconnect(t *testing.T) {
	p := fixture(t, true)
	s := p.open()
	connect(t, s)
	if err := s.RegisterOrganization(t.Context(), org); err != nil {
		t.Fatal(err)
	}
	if other, err := Open(p.cfg); err != ErrStorage || other != nil {
		t.Fatal("double ownership")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(p.cfg.Directory)
	if err != nil || len(files) != 2 {
		t.Fatal("expected two encrypted records")
	}
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join(p.cfg.Directory, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range []string{"private-code", "access-private", "refresh-private", p.cfg.ClientSecret, workspace, personal.Account, org.Account, "PRIVATE KEY"} {
			if strings.Contains(file.Name()+string(data), value) {
				t.Fatal("plaintext in storage")
			}
		}
	}
	s = p.open()
	if !slices.Equal(s.Registrations(), []teamrepos.GitHubRegistration{personal, org}) {
		t.Fatal("lost registrations")
	}
	c, err := teamrepos.NewGitHubCatalog(s.Registrations(), s, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []teamrepos.GitHubRegistration{personal, org} {
		id := int64(7)
		if r == personal {
			id = 8
		}
		for range 2 {
			repo, err := c.Repository(t.Context(), r.Principal, id, teamrepos.Read)
			if err != nil || repo.ID != id {
				t.Fatal("catalog lookup failed", err)
			}
		}
		if err := s.Disconnect(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		if err := s.Disconnect(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		before := p.calls.Load()
		if _, err := c.Installation(t.Context(), r.Principal); err != teamrepos.ErrDenied || p.calls.Load() != before {
			t.Fatal("stale catalog retained access")
		}
	}
	if p.mint.Load() != p.released.Load() {
		t.Fatalf("organization reads minted %d grants but released %d", p.mint.Load(), p.released.Load())
	}
	if p.revoked.Load() != 1 || p.mint.Load() != 2 {
		t.Fatal("unexpected remote effects")
	}
	s.Close()
	if len(p.open().Registrations()) != 0 {
		t.Fatal("revocation lost on restart")
	}
}

func TestConcurrentRefresh(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	for n := 1; n <= 2; n++ {
		p.now = p.now.Add(time.Hour)
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				got, err := s.UserToken(t.Context(), personal)
				if err != nil || got != fmt.Sprintf("access-private-%d", n) {
					t.Error("refresh failed", err)
				}
			})
		}
		wg.Wait()
		s.Close()
		s = p.open()
		if p.refresh.Load() != int32(n) {
			t.Fatal("duplicate refresh")
		}
	}
}

func TestUncertainRefresh(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	p.now = p.now.Add(time.Hour)
	before := p.calls.Load()
	p.intercept = func(*http.Request) (*http.Response, error) {
		return nil, errors.New("access-private sensitive transport error")
	}
	if token, err := s.UserToken(t.Context(), personal); err != teamrepos.ErrUnavailable || token != "" {
		t.Fatal("unredacted or accepted failure")
	}
	s.Close()
	s = p.open()
	if token, err := s.UserToken(t.Context(), personal); err == nil || token != "" || p.calls.Load() != before+1 || len(s.Registrations()) != 0 {
		t.Fatal("replayed failed rotation")
	}
	p.intercept = nil
	connect(t, s)
}

func TestDisconnectedDuringMint(t *testing.T) {
	p := fixture(t, true)
	s := p.open()
	if err := s.RegisterOrganization(t.Context(), org); err != nil {
		t.Fatal(err)
	}
	released := false
	p.intercept = func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodDelete {
			if req.URL.String() != "https://api.github.com/installation/token" || req.Header.Get("Authorization") != "Bearer short-installation" || released {
				t.Fatal("incorrect late token cleanup")
			}
			released = true
			return reply(204, ""), nil
		}
		if err := s.Disconnect(t.Context(), org); err != nil {
			t.Fatal(err)
		}
		return nil, nil
	}
	if token, err := s.InstallationToken(t.Context(), org); token != "" || err != teamrepos.ErrDenied {
		t.Fatal("late token escaped")
	}
	if !released {
		t.Fatal("late token retained after disconnect")
	}
}
