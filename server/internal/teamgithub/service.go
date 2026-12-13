// Package teamgithub owns server-side GitHub App credentials.
package teamgithub

import (
	"context"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

type Config struct {
	Directory                           string
	Box                                 *secretbox.Box
	PersonalAppID                       int64
	ClientID, ClientSecret, RedirectURI string
	OrganizationAppID                   int64
	OrganizationPrivateKeyPEM           []byte
	Transport                           http.RoundTripper
}

type Service struct {
	mu                         sync.Mutex
	entries                    map[int64]*entry
	root                       *os.Root
	dir                        *os.File
	box                        *secretbox.Box
	personalID, organizationID int64
	clientID, secret, redirect string
	key                        *rsa.PrivateKey
	http                       *http.Client
	now                        func() time.Time
}

var _ teamrepos.GitHubTokens = (*Service)(nil)

var clientPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{3,128}$`)
var verifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

var ErrStorage = errors.New("github credential storage unavailable")
var ErrRevocation = errors.New("github token revocation unconfirmed")

type record struct {
	Registration            teamrepos.GitHubRegistration
	Access, Refresh         string
	Expires, RefreshExpires time.Time
	Interrupted             bool
}

type entry struct {
	record
	busy         chan struct{}
	disconnected bool
}

// Open requires a dedicated private directory under a trusted parent.
// Configure either app or both. The personal app must issue expiring tokens.
func Open(c Config) (*Service, error) {
	if c.Box == nil || c.PersonalAppID == c.OrganizationAppID || c.PersonalAppID < 0 || c.OrganizationAppID < 0 || c.PersonalAppID >= 1<<53 || c.OrganizationAppID >= 1<<53 {
		return nil, teamrepos.ErrDenied
	}
	if c.PersonalAppID != 0 {
		u, err := url.Parse(c.RedirectURI)
		if !clientPattern.MatchString(c.ClientID) || c.ClientSecret == "" || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, teamrepos.ErrDenied
		}
	}

	if c.Transport == nil {
		c.Transport = &http.Transport{ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second}
	}
	s := &Service{
		entries: make(map[int64]*entry), box: c.Box, now: time.Now,
		personalID: c.PersonalAppID, organizationID: c.OrganizationAppID,
		clientID: c.ClientID, secret: c.ClientSecret, redirect: c.RedirectURI,
		http: &http.Client{
			Transport: c.Transport, Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if c.OrganizationAppID != 0 {
		key, err := jwt.ParseRSAPrivateKeyFromPEM(c.OrganizationPrivateKeyPEM)
		if err != nil || key.N.BitLen() < 2048 {
			return nil, teamrepos.ErrDenied
		}
		s.key = key
	}
	if err := s.load(c.Directory); err != nil {
		return nil, err
	}
	return s, nil
}

// Registrations returns a snapshot for a trusted catalog, never a client response.
func (s *Service) Registrations() []teamrepos.GitHubRegistration {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []teamrepos.GitHubRegistration
	for _, e := range s.entries {
		if e.disconnected || e.Interrupted {
			continue
		}
		if e.Registration.Source == teamrepos.Personal && !e.RefreshExpires.After(s.now()) {
			continue
		}
		out = append(out, e.Registration)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstallationID < out[j].InstallationID })
	return out
}

// ConnectPersonal accepts only a server-bound registration and a code from
// a consumed, session-bound OAuth state. The caller owns PKCE state.
func (s *Service) ConnectPersonal(ctx context.Context, r teamrepos.GitHubRegistration, code, verifier string) error {
	if r.Source != teamrepos.Personal || code == "" || !verifierPattern.MatchString(verifier) {
		return teamrepos.ErrDenied
	}
	return s.register(ctx, r, code, verifier)
}

// RegisterOrganization requires administrator approval for this entire installation.
func (s *Service) RegisterOrganization(ctx context.Context, r teamrepos.GitHubRegistration) error {
	if r.Source != teamrepos.Organization {
		return teamrepos.ErrDenied
	}
	return s.register(ctx, r, "", "")
}

func (s *Service) catalog(r teamrepos.GitHubRegistration, t teamrepos.GitHubTokens) (*teamrepos.GitHubCatalog, error) {
	if (r.Source == teamrepos.Personal && r.AppID != s.personalID) || (r.Source == teamrepos.Organization && r.AppID != s.organizationID) {
		return nil, teamrepos.ErrDenied
	}
	return teamrepos.NewGitHubCatalog([]teamrepos.GitHubRegistration{r}, t, s.http.Transport)
}

func (s *Service) register(ctx context.Context, r teamrepos.GitHubRegistration, code, verifier string) error {
	candidate := &proof{}
	catalog, err := s.catalog(r, candidate)
	if err != nil {
		return err
	}
	s.mu.Lock()
	existing := s.entries[r.InstallationID]
	if s.root == nil || existing != nil && (existing.Registration != r || existing.disconnected || existing.busy != nil) {
		s.mu.Unlock()
		return teamrepos.ErrDenied
	}
	e := &entry{record: record{Registration: r, Interrupted: true}, busy: make(chan struct{})}
	if existing != nil {
		e.record = existing.record
	}
	s.entries[r.InstallationID] = e
	s.mu.Unlock()

	next := record{Registration: r}
	if r.Source == teamrepos.Personal {
		next, err = s.exchange(ctx, r, code, verifier, "")
		candidate.user = next.Access
	} else {
		candidate.jwt, err = s.sign()
	}
	if err == nil {
		_, err = catalog.Installation(ctx, r.Principal)
	}
	if err == nil && ctx.Err() != nil {
		err = teamrepos.ErrUnavailable
	}
	return s.finish(e, next, err, existing == nil)
}

// Publish the result before waking either token readers or a disconnect
// waiting to revoke the newly rotated credential.
func (s *Service) finish(e *entry, next record, err error, first bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer close(e.busy)
	e.busy = nil
	if e.disconnected || s.root == nil {
		if err == nil && next.Access != "" {
			e.Access = next.Access
		}
		return teamrepos.ErrDenied
	}
	if err == nil {
		err = s.save(next)
	}
	if err == nil {
		e.record = next
	} else if first {
		delete(s.entries, e.Registration.InstallationID)
	} else if e.Registration.Source == teamrepos.Personal && e.Refresh == "" {
		e.Interrupted = true
	}
	return err
}

// proof is private to a one-registration catalog during identity verification.
type proof struct{ user, jwt string }

func (p *proof) UserToken(context.Context, teamrepos.GitHubRegistration) (string, error) {
	return p.user, nil
}
func (p *proof) AppJWT(context.Context, teamrepos.GitHubRegistration) (string, error) {
	return p.jwt, nil
}
func (*proof) InstallationToken(context.Context, teamrepos.GitHubRegistration) (string, error) {
	return "", teamrepos.ErrDenied
}

func (s *Service) UserToken(ctx context.Context, r teamrepos.GitHubRegistration) (string, error) {
	for {
		s.mu.Lock()
		e := s.entries[r.InstallationID]
		if e == nil || e.disconnected || r.Source != teamrepos.Personal || e.Registration != r {
			s.mu.Unlock()
			return "", teamrepos.ErrDenied
		}
		if done := e.busy; done != nil {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return "", teamrepos.ErrUnavailable
			case <-done:
				continue
			}
		}
		if e.Interrupted || ctx.Err() != nil {
			s.mu.Unlock()
			return "", teamrepos.ErrUnavailable
		}
		if !e.RefreshExpires.After(s.now()) {
			s.mu.Unlock()
			return "", teamrepos.ErrDenied
		}
		if e.Expires.After(s.now().Add(time.Minute)) {
			token := e.Access
			s.mu.Unlock()
			return token, nil
		}
		// A lost refresh response may already have consumed the old refresh token.
		old := e.Refresh
		marker := e.record
		marker.Interrupted = true
		marker.Refresh = ""
		if err := s.save(marker); err != nil {
			s.mu.Unlock()
			return "", err
		}
		e.Refresh = ""
		e.busy = make(chan struct{})
		s.mu.Unlock()

		next, err := s.exchange(ctx, r, "", "", old)
		if err == nil {
			var c *teamrepos.GitHubCatalog
			c, err = s.catalog(r, &proof{user: next.Access})
			if err == nil {
				_, err = c.Installation(ctx, r.Principal)
			}
		}
		if err = s.finish(e, next, err, false); err != nil {
			return "", err
		}
		return next.Access, nil
	}
}

func (s *Service) authorized(r teamrepos.GitHubRegistration) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[r.InstallationID]
	if r.Source != teamrepos.Organization || e == nil || e.Registration != r || e.Interrupted || e.disconnected {
		return nil
	}
	return e
}

func (s *Service) AppJWT(ctx context.Context, r teamrepos.GitHubRegistration) (string, error) {
	if ctx.Err() != nil {
		return "", teamrepos.ErrUnavailable
	}
	e := s.authorized(r)
	if e == nil {
		return "", teamrepos.ErrDenied
	}
	signed, err := s.sign()
	if s.authorized(r) != e {
		return "", teamrepos.ErrDenied
	}
	return signed, err
}

// Disconnect blocks new lookups before waiting for an in-flight exchange.
// Removing an organization binding does not uninstall the shared GitHub App.
func (s *Service) Disconnect(ctx context.Context, r teamrepos.GitHubRegistration) error {
	s.mu.Lock()
	e := s.entries[r.InstallationID]
	if s.root == nil || e != nil && (e.Registration != r || e.disconnected) {
		s.mu.Unlock()
		return teamrepos.ErrDenied
	}
	if e == nil {
		s.mu.Unlock()
		return nil
	}
	e.disconnected = true
	storageErr := s.remove(r)
	done := e.busy
	s.mu.Unlock()
	if done != nil {
		<-done
	}
	var revokeErr error
	if r.Source == teamrepos.Personal && e.Access != "" {
		revokeErr = s.revoke(ctx, e.Access)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if storageErr != nil {
		// Keep the binding disabled and allow a subsequent removal after repair.
		e.Interrupted = true
		e.disconnected = false
		e.Refresh = ""
		if revokeErr == nil {
			e.Access = ""
		}
		return storageErr
	}
	delete(s.entries, r.InstallationID)
	return revokeErr
}
