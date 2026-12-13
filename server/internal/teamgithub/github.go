package teamgithub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/multica-ai/multica/server/internal/teamrepos"
)

func (s *Service) sign() (string, error) {
	now := s.now()
	token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": strconv.FormatInt(s.organizationID, 10), "iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix(),
	}).SignedString(s.key)
	if err != nil {
		return "", teamrepos.ErrUnavailable
	}
	return token, nil
}

func (s *Service) send(req *http.Request, status int, dst any) error {
	req.Header.Set("Accept", "application/json")
	if req.URL.Host == "api.github.com" {
		req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.http.Do(req)
	if err != nil {
		return teamrepos.ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		return teamrepos.ErrUnavailable
	}
	if dst == nil {
		return nil
	}
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(b) > limit || json.Unmarshal(b, dst) != nil {
		return teamrepos.ErrUnavailable
	}
	return nil
}

func validToken(v string) bool {
	if v == "" || len(v) > 16384 {
		return false
	}
	for _, ch := range v {
		if ch < 33 || ch > 126 {
			return false
		}
	}
	return true
}

func (s *Service) exchange(ctx context.Context, r teamrepos.GitHubRegistration, code, verifier, refresh string) (record, error) {
	form := url.Values{"client_id": {s.clientID}, "client_secret": {s.secret}}
	if refresh != "" {
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", refresh)
	} else {
		form.Set("code", code)
		form.Set("redirect_uri", s.redirect)
		form.Set("code_verifier", verifier)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://github.com/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return record{}, teamrepos.ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var v struct {
		Error          string
		Scope          string
		Type           string `json:"token_type"`
		Access         string `json:"access_token"`
		Refresh        string `json:"refresh_token"`
		Expires        int64  `json:"expires_in"`
		RefreshExpires int64  `json:"refresh_token_expires_in"`
	}
	now := s.now()
	if err = s.send(req, 200, &v); err != nil {
		return record{}, err
	}
	if v.Error != "" || !validToken(v.Access) {
		return record{}, teamrepos.ErrUnavailable
	}
	s.mu.Lock()
	blocked := s.protected(r, v.Access)
	s.mu.Unlock()
	if blocked {
		return record{}, teamrepos.ErrDenied
	}
	if v.Scope != "" || !strings.EqualFold(v.Type, "bearer") ||
		!validToken(v.Refresh) || v.Refresh == refresh || v.Refresh == v.Access ||
		v.Expires <= 60 || v.Expires > 28800 || v.RefreshExpires <= v.Expires || v.RefreshExpires > 366*86400 {
		return record{Registration: r, Access: v.Access}, teamrepos.ErrUnavailable
	}
	return record{Registration: r, Access: v.Access, Refresh: v.Refresh, Expires: now.Add(time.Duration(v.Expires) * time.Second), RefreshExpires: now.Add(time.Duration(v.RefreshExpires) * time.Second)}, nil
}

// Disconnect only this token. Revoking the application grant would also
// disconnect other authorizations for this GitHub account.
func (s *Service) revoke(ctx context.Context, access string) error {
	body, _ := json.Marshal(map[string]string{"access_token": access})
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "https://api.github.com/applications/"+s.clientID+"/token", bytes.NewReader(body))
	if err != nil {
		return ErrRevocation
	}
	req.SetBasicAuth(s.clientID, s.secret)
	if s.send(req, 204, nil) != nil {
		return ErrRevocation
	}
	return nil
}

func (s *Service) InstallationToken(ctx context.Context, r teamrepos.GitHubRegistration) (string, error) {
	return s.mintInstallationToken(ctx, r, installationGrant{Permissions: map[string]string{"contents": "read"}})
}

// WriteInstallationToken is only for trusted executors after task and repository
// authorization. Keep it out of the settings catalog and HTTP handlers.
func (s *Service) WriteInstallationToken(ctx context.Context, r teamrepos.GitHubRegistration, repositoryID int64, op teamrepos.Operation) (string, error) {
	if !r.OrganizationApproved || repositoryID <= 0 || repositoryID >= 1<<53 {
		return "", teamrepos.ErrDenied
	}
	grant := installationGrant{RepositoryIDs: []int64{repositoryID}}
	switch op {
	case teamrepos.Push:
		grant.Permissions = map[string]string{"contents": "write"}
	case teamrepos.CreatePR:
		grant.Permissions = map[string]string{"contents": "read", "pull_requests": "write"}
	default:
		return "", teamrepos.ErrDenied
	}
	return s.mintInstallationToken(ctx, r, grant)
}

// ReleaseInstallationToken only accepts a fresh installation token owned by
// one operation. Cancellation must not skip cleanup, and cleanup failure must
// not change a publication receipt or cause another mutation.
func (s *Service) ReleaseInstallationToken(token string) {
	if !validToken(token) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "https://api.github.com/installation/token", nil)
	if err == nil {
		req.Header.Set("Authorization", "Bearer "+token)
		err = s.send(req, http.StatusNoContent, nil)
	}
	if err != nil {
		slog.Warn("could not confirm GitHub installation token revocation")
	}
}

type installationGrant struct {
	RepositoryIDs []int64           `json:"repository_ids,omitempty"`
	Permissions   map[string]string `json:"permissions"`
}

func (s *Service) mintInstallationToken(ctx context.Context, r teamrepos.GitHubRegistration, grant installationGrant) (token string, err error) {
	if ctx.Err() != nil {
		return "", teamrepos.ErrUnavailable
	}
	e := s.authorized(r)
	if e == nil {
		return "", teamrepos.ErrDenied
	}
	signed, err := s.sign()
	if err != nil {
		return "", err
	}
	endpoint := "https://api.github.com/app/installations/" + strconv.FormatInt(r.InstallationID, 10) + "/access_tokens"
	body, _ := json.Marshal(grant)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", teamrepos.ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+signed)
	var out struct {
		Token        string
		Expires      json.RawMessage `json:"expires_at"`
		Permissions  map[string]string
		Selection    string `json:"repository_selection"`
		Repositories []struct {
			ID    int64
			Owner struct {
				ID   int64
				Type string
			}
		}
	}
	// A type error elsewhere in the response can leave a decoded token.
	// Keep cleanup armed through decoding and all authorization checks.
	defer func() {
		if token == "" {
			s.ReleaseInstallationToken(out.Token)
		}
	}()
	if err = s.send(req, 201, &out); err != nil {
		return "", err
	}
	if s.authorized(r) != e {
		return "", teamrepos.ErrDenied
	}
	now := s.now()
	var expires time.Time
	if ctx.Err() != nil || !validToken(out.Token) || json.Unmarshal(out.Expires, &expires) != nil || !expires.After(now) || expires.After(now.Add(61*time.Minute)) {
		return "", teamrepos.ErrUnavailable
	}
	if out.Permissions["metadata"] == "read" {
		delete(out.Permissions, "metadata")
	}
	if !maps.Equal(out.Permissions, grant.Permissions) {
		return "", teamrepos.ErrUnavailable
	}
	if len(grant.RepositoryIDs) != 0 {
		if out.Selection != "selected" || len(out.Repositories) != 1 {
			return "", teamrepos.ErrUnavailable
		}
		repo := out.Repositories[0]
		if repo.ID != grant.RepositoryIDs[0] || repo.Owner.ID != r.AccountID || repo.Owner.Type != "Organization" {
			return "", teamrepos.ErrUnavailable
		}
	}
	return out.Token, nil
}

// PullRequestReadToken permits inspection of a lost draft response without
// issuing a token capable of creating another pull request.
func (s *Service) PullRequestReadToken(ctx context.Context, r teamrepos.GitHubRegistration, repositoryID int64) (string, error) {
	if !r.OrganizationApproved || repositoryID <= 0 || repositoryID >= 1<<53 {
		return "", teamrepos.ErrDenied
	}
	return s.mintInstallationToken(ctx, r, installationGrant{RepositoryIDs: []int64{repositoryID}, Permissions: map[string]string{"contents": "read", "pull_requests": "read"}})
}
