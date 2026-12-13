package teamgithub

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamrepos"
)

func TestWrongAccountRevokesCandidate(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	p.intercept = func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/user" {
			return reply(200, `{"id":2,"type":"User"}`), nil
		}
		return nil, nil
	}
	if err := s.ConnectPersonal(t.Context(), personal, "private-code", verifier); err != teamrepos.ErrDenied || p.revoked.Load() != 1 {
		t.Fatal("wrong account token left live", err)
	}
}

func TestRetryDisconnectAfterRestart(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	p.intercept = func(r *http.Request) (*http.Response, error) { return reply(503, ""), nil }
	if s.Disconnect(t.Context(), personal) != ErrRevocation {
		t.Fatal("lost uncertainty")
	}
	s.Close()
	before := p.calls.Load()
	s = p.open()
	if before != p.calls.Load() || len(s.Registrations()) != 0 {
		t.Fatal("replayed or restored pending revocation")
	}
	p.intercept = func(r *http.Request) (*http.Response, error) {
		if _, ok := r.Context().Deadline(); !ok || r.Context().Err() != nil {
			t.Error("cleanup needs fresh bounded context")
		}
		return nil, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if s.Disconnect(ctx, personal) != nil || s.Disconnect(ctx, personal) != nil || p.revoked.Load() != 1 {
		t.Fatal("remote retry lost or duplicated")
	}
}

func TestDroppedPersonalApp(t *testing.T) {
	p := fixture(t, true)
	s := p.open()
	connect(t, s)
	if err := s.RegisterOrganization(t.Context(), org); err != nil {
		t.Fatal(err)
	}
	s.Close()
	p.cfg.PersonalAppID = 0
	before := p.calls.Load()
	s = p.open()
	if regs := s.Registrations(); len(regs) != 1 || regs[0] != org || p.calls.Load() != before {
		t.Fatal("removed source disrupted other installations")
	}
}

func TestRejectedSaveRevokesCandidate(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	p := fixture(t, false)
	s := p.open()
	if err := os.Chmod(p.cfg.Directory, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(p.cfg.Directory, 0700)
	if err := s.ConnectPersonal(t.Context(), personal, "private-code", verifier); err != ErrStorage || p.revoked.Load() != 1 {
		t.Fatal("unsaved token left live", err)
	}
}

func TestDirectoryIdentity(t *testing.T) {
	for _, change := range []string{"user", "workspace", "account", "removed"} {
		t.Run(change, func(t *testing.T) {
			p := fixture(t, false)
			s := p.open()
			connect(t, s)
			s.Close()
			changed := personal
			switch change {
			case "user":
				changed.User = workspace
			case "workspace":
				changed.Workspace = user
			case "account":
				changed.AccountID++
			}
			p.cfg.DirectoryBindings = []teamrepos.GitHubRegistration{changed}
			if change == "removed" {
				p.cfg.DirectoryBindings = []teamrepos.GitHubRegistration{}
			}
			before := p.calls.Load()
			s = p.open()
			if len(s.Registrations()) != 0 || len(s.Quarantined()) != 1 {
				t.Fatal("removed binding remained active")
			}
			if token, err := s.UserToken(t.Context(), personal); token != "" || err != teamrepos.ErrDenied {
				t.Fatal("old credential escaped")
			}
			if err := s.ConnectPersonal(t.Context(), personal, "private-code", verifier); err != teamrepos.ErrDenied {
				t.Fatal("unregistered callback")
			}
			if err := s.Disconnect(t.Context(), personal); err != teamrepos.ErrDenied {
				t.Fatal("old identity retained control")
			}
			if change != "removed" {
				if err := s.Disconnect(t.Context(), changed); err != nil {
					t.Fatal(err)
				}
			}
			if p.calls.Load() != before {
				t.Fatal("implicit remote effect")
			}
			id := s.Quarantined()[0]
			s.Close()
			p.cfg.DirectoryBindings = []teamrepos.GitHubRegistration{personal}
			s = p.open()
			if len(s.Registrations()) != 0 || p.calls.Load() != before {
				t.Fatal("restoring directory revived old grant")
			}
			p.intercept = func(*http.Request) (*http.Response, error) { return reply(500, ""), nil }
			if s.RevokeQuarantined(t.Context(), id) != ErrRevocation {
				t.Fatal("lost operator retry")
			}
			s.Close()
			p.intercept = nil
			s = p.open()
			if s.RevokeQuarantined(t.Context(), id) != nil || s.RevokeQuarantined(t.Context(), id) != nil || p.revoked.Load() != 1 || len(s.Quarantined()) != 0 {
				t.Fatal("operator retry did not converge")
			}
		})
	}
}

func TestRenameLegacyRecord(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	if err := s.save(record{Registration: personal, Access: "access-private-0", Refresh: "refresh-private-0", Expires: p.now.Add(time.Hour), RefreshExpires: p.now.Add(24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	renamed := personal
	renamed.Account = "Renamed"
	p.cfg.DirectoryBindings = []teamrepos.GitHubRegistration{renamed}
	s = p.open()
	p.cfg.DirectoryBindings[0] = personal
	if token, err := s.UserToken(t.Context(), renamed); token != "access-private-0" || err != nil || p.calls.Load() != 0 {
		t.Fatal("rename lost authorization")
	}
	if s.Disconnect(t.Context(), personal) != teamrepos.ErrDenied {
		t.Fatal("snapshot was mutated")
	}
	p.now = p.now.Add(time.Hour)
	if token, err := s.UserToken(t.Context(), renamed); token != "access-private-1" || err != nil {
		t.Fatal("rotation after rename failed", err)
	}
	s.Close()
	p.cfg.DirectoryBindings[0] = renamed
	s = p.open()
	if s.Disconnect(t.Context(), renamed) != nil {
		t.Fatal("renamed record could not be removed")
	}
	s.Close()
	if len(p.open().Registrations()) != 0 {
		t.Fatal("legacy record survived removal")
	}
}

func TestFailureAfterRevocationCannotRestore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	p.intercept = func(r *http.Request) (*http.Response, error) {
		if err := os.Chmod(p.cfg.Directory, 0500); err != nil {
			t.Fatal(err)
		}
		return nil, nil
	}
	defer os.Chmod(p.cfg.Directory, 0700)
	if s.Disconnect(t.Context(), personal) != ErrStorage || p.revoked.Load() != 1 {
		t.Fatal("expected local cleanup failure")
	}
	s.Close()
	if err := os.Chmod(p.cfg.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	p.intercept = nil
	s = p.open()
	if token, err := s.UserToken(t.Context(), personal); err != teamrepos.ErrDenied || token != "" || len(s.Registrations()) != 0 {
		t.Fatal("failed removal revived credential")
	}
}

func TestReassignedInstallation(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	s.Close()
	changed := personal
	changed.User = workspace
	p.cfg.DirectoryBindings = []teamrepos.GitHubRegistration{changed}
	s = p.open()
	if err := s.ConnectPersonal(t.Context(), changed, "private-code", verifier); err != teamrepos.ErrDenied || p.revoked.Load() != 0 {
		t.Fatal("new owner obtained or revoked quarantined token", err)
	}
	p.refresh.Store(1)
	p.intercept = func(r *http.Request) (*http.Response, error) {
		if r.Method == "POST" {
			return reply(200, `{"access_token":"access-private-1","refresh_token":"refresh-private-1","token_type":"bearer","expires_in":3600,"refresh_token_expires_in":100000}`), nil
		}
		return nil, nil
	}
	if err := s.ConnectPersonal(t.Context(), changed, "private-code", verifier); err != nil {
		t.Fatal("stale record occupied installation", err)
	}
	if p.revoked.Load() != 0 {
		t.Fatal("implicit stale cleanup")
	}
	if err := s.RevokeQuarantined(t.Context(), s.Quarantined()[0]); err != nil {
		t.Fatal(err)
	}
	if token, err := s.UserToken(t.Context(), changed); err != nil || token != "access-private-1" {
		t.Fatal("new grant lost")
	}
}

func TestReplacementDeletesOnlySupersededToken(t *testing.T) {
	for _, scenario := range []string{"refresh", "reconnect", "failed refresh"} {
		t.Run(scenario, func(t *testing.T) {
			p := fixture(t, false)
			s := p.open()
			connect(t, s)
			var deleted []string
			p.intercept = func(r *http.Request) (*http.Response, error) {
				if r.Method == "POST" && scenario == "reconnect" {
					p.refresh.Store(1)
					return reply(200, `{"access_token":"access-private-1","refresh_token":"refresh-private-1","token_type":"bearer","expires_in":3600,"refresh_token_expires_in":100000}`), nil
				}
				if r.URL.Path == "/user" && scenario == "failed refresh" {
					return reply(200, `{"id":2,"type":"User"}`), nil
				}
				if r.Method == "DELETE" {
					var body map[string]string
					if r.URL.Path != "/applications/client-1/token" || json.NewDecoder(r.Body).Decode(&body) != nil {
						t.Fatal("expected individual token deletion")
					}
					deleted = append(deleted, body["access_token"])
					return reply(204, ""), nil
				}
				return nil, nil
			}
			if scenario == "reconnect" {
				connect(t, s)
			} else {
				p.now = p.now.Add(time.Hour)
			}
			token, err := s.UserToken(t.Context(), personal)
			if scenario == "failed refresh" {
				if token != "" || err != teamrepos.ErrDenied || len(deleted) != 1 || deleted[0] != "access-private-1" {
					t.Fatal("failed rotation did not discard candidate")
				}
			} else if token != "access-private-1" || err != nil || len(deleted) != 1 || deleted[0] != "access-private-0" {
				t.Fatal("replacement revoked wrong token")
			}
		})
	}
}

func TestDisconnectCanceledWhileExchangeBlocked(t *testing.T) {
	p := fixture(t, false)
	s := p.open()
	connect(t, s)
	entered, release := make(chan struct{}), make(chan struct{})
	p.intercept = func(r *http.Request) (*http.Response, error) {
		if r.Method == "POST" {
			close(entered)
			<-release
		}
		return nil, nil
	}
	result := make(chan error, 1)
	go func() { result <- s.ConnectPersonal(t.Context(), personal, "private-code", verifier) }()
	<-entered
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() { done <- s.Disconnect(ctx, personal) }()
	select {
	case err := <-done:
		if err != ErrRevocation {
			close(release)
			t.Fatal("uncertain disconnect reported success", err)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("disconnect waited indefinitely")
	}
	close(release)
	if <-result != teamrepos.ErrDenied || s.Disconnect(t.Context(), personal) != nil || p.revoked.Load() != 1 {
		t.Fatal("disconnect retry did not converge")
	}
}
