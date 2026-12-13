package teamgithub

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

func TestRejectForgedBinding(t *testing.T) {
	p := fixture(t, true)
	s := p.open()
	ctx := t.Context()
	connect(t, s)
	if err := s.RegisterOrganization(ctx, org); err != nil {
		t.Fatal(err)
	}
	before := p.calls.Load()
	for _, r := range []teamrepos.GitHubRegistration{personal, org} {
		for _, change := range []func(*teamrepos.GitHubRegistration){
			func(b *teamrepos.GitHubRegistration) { b.Workspace = user },
			func(b *teamrepos.GitHubRegistration) { b.User = workspace },
			func(b *teamrepos.GitHubRegistration) { b.AccountID++ },
			func(b *teamrepos.GitHubRegistration) { b.InstallationID++ },
			func(b *teamrepos.GitHubRegistration) { b.AppID++ },
			func(b *teamrepos.GitHubRegistration) { b.Source = "other" },
			func(b *teamrepos.GitHubRegistration) { b.Account = "other" },
			func(b *teamrepos.GitHubRegistration) { b.OrganizationApproved = !b.OrganizationApproved },
		} {
			b := r
			change(&b)
			for _, get := range []func(context.Context, teamrepos.GitHubRegistration) (string, error){s.UserToken, s.AppJWT, s.InstallationToken} {
				if token, err := get(ctx, b); token != "" || err != teamrepos.ErrDenied {
					t.Fatal("forged binding accepted")
				}
			}
			if b.InstallationID == r.InstallationID && s.Disconnect(ctx, b) != teamrepos.ErrDenied {
				t.Fatal("forged disconnect")
			}
		}
	}
	if _, err := s.UserToken(ctx, org); err != teamrepos.ErrDenied {
		t.Fatal("organization signed in as user")
	}
	if _, err := s.AppJWT(ctx, personal); err != teamrepos.ErrDenied {
		t.Fatal("personal fallback")
	}
	if _, err := s.InstallationToken(ctx, personal); err != teamrepos.ErrDenied {
		t.Fatal("personal installation minted")
	}
	denied := org
	denied.OrganizationApproved = false
	if s.RegisterOrganization(ctx, denied) != teamrepos.ErrDenied || s.RegisterOrganization(ctx, personal) != teamrepos.ErrDenied || s.ConnectPersonal(ctx, org, "private-code", verifier) != teamrepos.ErrDenied || p.calls.Load() != before {
		t.Fatal("invalid request reached provider")
	}
	cfg := p.cfg
	cfg.OrganizationAppID = cfg.PersonalAppID
	if _, err := Open(cfg); err != teamrepos.ErrDenied {
		t.Fatal("shared app accepted")
	}
}

func TestRejectProviderMismatch(t *testing.T) {
	p := fixture(t, true)
	s := p.open()
	for _, tc := range []struct {
		path, body string
		org        bool
	}{
		{"/user", `{"id":2,"type":"User"}`, false},
		{"/user/installations", `{"total_count":1,"installations":[` + strings.Replace(personalInstall, `"app_id":101`, `"app_id":202`, 1) + `]}`, false},
		{"/user/installations", `{"total_count":0,"installations":[]}`, false},
		{"/app/installations/22", strings.Replace(orgInstall, "Organization", "User", 1), true},
		{"/app/installations/22", strings.Replace(orgInstall, `"id":2,`, `"id":3,`, 1), true},
		{"/app/installations/22", strings.Replace(orgInstall, "null", `"suspended"`, 1), true},
	} {
		p.intercept = func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == tc.path {
				return reply(200, tc.body), nil
			}
			return nil, nil
		}
		var err error
		if tc.org {
			err = s.RegisterOrganization(t.Context(), org)
		} else {
			err = s.ConnectPersonal(t.Context(), personal, "private-code", verifier)
		}
		if err != teamrepos.ErrDenied || len(s.Registrations()) != 0 {
			t.Fatal("mismatched installation accepted", tc.path, err)
		}
	}
}

func TestUnsafeResponses(t *testing.T) {
	p := fixture(t, true)
	s := p.open()
	if err := s.RegisterOrganization(t.Context(), org); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"contents":"write"}`, `{"contents":"read","issues":"read"}`, `{"contents":"read","metadata":"write"}`, `{}`,
	} {
		p.intercept = func(*http.Request) (*http.Response, error) {
			return reply(201, fmt.Sprintf(`{"token":"hidden","permissions":%s,"expires_at":%q}`, body, p.now.Add(time.Hour).Format(time.RFC3339))), nil
		}
		if token, err := s.InstallationToken(t.Context(), org); err != teamrepos.ErrUnavailable || token != "" {
			t.Fatal("excess permissions accepted")
		}
	}
	for _, status := range []int{200, 307, 401, 502} {
		before := p.calls.Load()
		p.intercept = func(*http.Request) (*http.Response, error) {
			res := reply(status, `{"error":"private-code","access_token":"access-private","token_type":"bearer"}`)
			res.Header.Set("Location", "https://example.invalid/leak")
			return res, nil
		}
		if err := s.ConnectPersonal(t.Context(), personal, "private-code", verifier); err != teamrepos.ErrUnavailable || p.calls.Load() != before+1 {
			t.Fatal("unsafe exchange or redirect")
		}
	}
	p.intercept = nil
	connect(t, s)
	p.intercept = func(*http.Request) (*http.Response, error) { return reply(500, "secret"), nil }
	if err := s.Disconnect(t.Context(), personal); err != ErrRevocation {
		t.Fatal("revocation failure hidden")
	}
	s.Close()
	s = p.open()
	if token, err := s.UserToken(t.Context(), personal); err != teamrepos.ErrDenied || token != "" {
		t.Fatal("remote failure revived grant")
	}
}

func TestPrivateDirectory(t *testing.T) {
	p := fixture(t, false)
	path := p.cfg.Directory
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p.cfg); err != ErrStorage {
		t.Fatal("public directory accepted")
	}
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := p.cfg
	cfg.Directory = path + "-link"
	if err := os.Symlink(path, cfg.Directory); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(cfg); err != ErrStorage {
		t.Fatal("symlink accepted")
	}
	s := p.open()
	connect(t, s)
	s.Close()
	files, err := os.ReadDir(path)
	if err != nil || len(files) != 1 {
		t.Fatal("missing record")
	}
	name := filepath.Join(path, files[0].Name())
	cfg = p.cfg
	cfg.Box, _ = secretbox.New(make([]byte, 32))
	if _, err := Open(cfg); err != ErrStorage {
		t.Fatal("wrong key accepted")
	}
	if err := os.Chmod(name, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p.cfg); err != ErrStorage {
		t.Fatal("public credential accepted")
	}
	if err := os.Chmod(name, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(name, name+"-other"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p.cfg); err != ErrStorage {
		t.Fatal("renamed ciphertext accepted")
	}
	data, err := os.ReadFile(name + "-other")
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 1
	if err := os.Remove(name + "-other"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p.cfg); err != ErrStorage {
		t.Fatal("tampering accepted")
	}
}

func TestDisconnectDuringRefresh(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	p.now = p.now.Add(time.Hour)
	entered := make(chan struct{})
	release := make(chan struct{})
	p.intercept = func(r *http.Request) (*http.Response, error) {
		if r.Method == "POST" {
			close(entered)
			<-release
		}
		return nil, nil
	}
	result := make(chan error, 1)
	go func() {
		token, err := s.UserToken(t.Context(), personal)
		if token != "" {
			t.Error("late access token escaped")
		}
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not start")
	}
	disconnected := make(chan error, 1)
	go func() { disconnected <- s.Disconnect(t.Context(), personal) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		files, err := os.ReadDir(p.cfg.Directory)
		if err != nil || time.Now().After(deadline) {
			close(release)
			t.Fatal("disconnect blocked on network")
		}
		var marker record
		if len(files) == 1 && s.read(files[0].Name(), &marker) && marker.Revoking {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if token, err := s.UserToken(ctx, personal); err != teamrepos.ErrDenied || token != "" {
		close(release)
		t.Fatal("access during disconnect")
	}
	close(release)
	if <-result != teamrepos.ErrDenied || <-disconnected != nil || p.revoked.Load() != 2 {
		t.Fatal("late rotation revived grant")
	}
	s.Close()
	if len(p.open().Registrations()) != 0 {
		t.Fatal("restart revived grant")
	}
}

func TestInterruptedRotationSnapshot(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	p.now = p.now.Add(time.Hour)
	copyConfig := p.cfg
	copyConfig.Directory = filepath.Join(t.TempDir(), "snapshot")
	if err := os.Mkdir(copyConfig.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	p.intercept = func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" {
			return nil, nil
		}
		files, err := os.ReadDir(p.cfg.Directory)
		if err != nil || len(files) != 1 {
			t.Fatal("missing durable marker")
		}
		name := files[0].Name()
		b, err := os.ReadFile(filepath.Join(p.cfg.Directory, name))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(copyConfig.Directory, name), b, 0600); err != nil {
			t.Fatal(err)
		}
		return nil, nil
	}
	if _, err := s.UserToken(t.Context(), personal); err != nil {
		t.Fatal(err)
	}
	recovered, err := Open(copyConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	before := p.calls.Load()
	if token, err := recovered.UserToken(t.Context(), personal); err == nil || token != "" || len(recovered.Registrations()) != 0 || before != p.calls.Load() {
		t.Fatal("replayed an interrupted rotation")
	}
}

func TestStorageFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	p.now = p.now.Add(time.Hour)
	if err := os.Chmod(p.cfg.Directory, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(p.cfg.Directory, 0700)
	before := p.calls.Load()
	if token, err := s.UserToken(t.Context(), personal); err != ErrStorage || token != "" || before != p.calls.Load() {
		t.Fatal("refresh started without durable marker")
	}
	if err := s.Disconnect(t.Context(), personal); err != ErrStorage {
		t.Fatal("failed removal reported success")
	}
	if token, err := s.UserToken(t.Context(), personal); err == nil || token != "" || len(s.Registrations()) != 0 {
		t.Fatal("failed removal retained access")
	}
	if err := os.Chmod(p.cfg.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.Disconnect(t.Context(), personal); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if len(p.open().Registrations()) != 0 || p.revoked.Load() != 1 {
		t.Fatal("repair did not converge")
	}
}

func TestFailedReconnectPreservesRegistration(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	p.intercept = func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/user" {
			return reply(200, `{"id":2,"type":"User"}`), nil
		}
		return nil, nil
	}
	if err := s.ConnectPersonal(t.Context(), personal, "private-code", verifier); err != teamrepos.ErrDenied {
		t.Fatal("wrong account accepted")
	}
	p.intercept = nil
	s.Close()
	s = p.open()
	if token, err := s.UserToken(t.Context(), personal); err != nil || token != "access-private-0" || p.revoked.Load() != 0 {
		t.Fatal("previous grant lost")
	}
}

func TestRefreshCannotSwitchAccount(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	p.now = p.now.Add(time.Hour)
	p.intercept = func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/user" {
			return reply(200, `{"id":2,"type":"User"}`), nil
		}
		return nil, nil
	}
	if token, err := s.UserToken(t.Context(), personal); err != teamrepos.ErrDenied || token != "" {
		t.Fatal("wrong owner after refresh")
	}
	s.Close()
	s = p.open()
	if token, err := s.UserToken(t.Context(), personal); err == nil || token != "" || len(s.Registrations()) != 0 || p.refresh.Load() != 1 {
		t.Fatal("unverified token persisted")
	}
}
