package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/teamgithub"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

type githubBinding struct {
	Workspace      string           `json:"workspace_id"`
	Owner          string           `json:"owner_id"`
	AccountID      int64            `json:"account_id"`
	Account        string           `json:"account"`
	InstallationID int64            `json:"installation_id"`
	AppID          int64            `json:"app_id"`
	Source         teamrepos.Source `json:"source"`
	Approved       bool             `json:"organization_approved"`
}

// Organization verification is lazy so merely starting a server never
// contacts GitHub. Only an explicitly registered installation can reach it.
type configuredGitHub struct {
	*teamgithub.Service
	organizations map[int64]*sync.Mutex
}

func (g *configuredGitHub) AppJWT(ctx context.Context, r teamrepos.GitHubRegistration) (string, error) {
	lock := g.organizations[r.InstallationID]
	if lock == nil {
		return "", teamrepos.ErrDenied
	}
	lock.Lock()
	defer lock.Unlock()
	for _, active := range g.Registrations() {
		if active == r {
			return g.Service.AppJWT(ctx, r)
		}
	}
	if err := g.RegisterOrganization(ctx, r); err != nil {
		return "", err
	}
	return g.Service.AppJWT(ctx, r)
}

func openTeamGitHub(h *handler.Handler, raw, repoDir, fileDir, uploads string, transport http.RoundTripper) (func(), error) {
	credDir := os.Getenv("MULTICA_TEAM_GITHUB_CREDENTIAL_DIR")
	if !teamStorageSeparated(repoDir, uploads, fileDir) || !teamStorageSeparated(credDir, uploads, repoDir) || !teamStorageSeparated(credDir, uploads, fileDir) || os.Getenv("MULTICA_TEAM_REPO_FIXTURES") != "" {
		return nil, teamrepos.ErrDenied
	}
	var bindings []githubBinding
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&bindings) != nil || dec.Decode(new(any)) != io.EOF || len(bindings) == 0 {
		return nil, teamrepos.ErrDenied
	}
	const name = "MULTICA_TEAM_GITHUB_SECRET_KEY"
	key, err := secretbox.LoadKey(name)
	if err != nil {
		return nil, err
	}
	previous, err := secretbox.LoadPreviousKey(name)
	if err != nil {
		return nil, err
	}
	var keys [][]byte
	if previous != nil {
		keys = append(keys, previous)
	}
	box, err := secretbox.New(key, keys...)
	if err != nil {
		return nil, err
	}
	cfg := teamgithub.Config{Directory: credDir, Box: box, Transport: transport}
	registrations := make([]teamrepos.GitHubRegistration, 0, len(bindings))
	g := &configuredGitHub{organizations: make(map[int64]*sync.Mutex)}
	for _, b := range bindings {
		if b.AppID <= 0 {
			return nil, teamrepos.ErrDenied
		}
		switch b.Source {
		case teamrepos.Personal:
			if cfg.PersonalAppID != 0 && cfg.PersonalAppID != b.AppID {
				return nil, teamrepos.ErrDenied
			}
			cfg.PersonalAppID = b.AppID
			cfg.ClientID = os.Getenv("MULTICA_TEAM_GITHUB_CLIENT_ID")
			cfg.ClientSecret = os.Getenv("MULTICA_TEAM_GITHUB_CLIENT_SECRET")
			cfg.RedirectURI = os.Getenv("MULTICA_TEAM_GITHUB_REDIRECT_URI")
		case teamrepos.Organization:
			if !b.Approved || cfg.OrganizationAppID != 0 && cfg.OrganizationAppID != b.AppID {
				return nil, teamrepos.ErrDenied
			}
			cfg.OrganizationAppID = b.AppID
			cfg.OrganizationPrivateKeyPEM = []byte(os.Getenv("MULTICA_TEAM_GITHUB_ORG_KEY"))
			g.organizations[b.InstallationID] = new(sync.Mutex)
		default:
			return nil, teamrepos.ErrDenied
		}
		scope := teamrepos.Scope{Workspace: b.Workspace, AccountID: b.AccountID, Source: b.Source, InstallationID: b.InstallationID}
		registrations = append(registrations, teamrepos.GitHubRegistration{Principal: teamrepos.Principal{Scope: scope, User: b.Owner}, AppID: b.AppID, Account: b.Account, OrganizationApproved: b.Approved})
	}
	catalog, err := teamrepos.NewGitHubCatalog(registrations, g, transport)
	if err != nil {
		return nil, err
	}
	cfg.DirectoryBindings = registrations
	g.Service, err = teamgithub.Open(cfg)
	if err != nil {
		return nil, err
	}
	if err = h.OpenTeamRepoCatalog(catalog, repoDir); err != nil {
		g.Close()
		return nil, err
	}
	closeStores := func() { h.TeamRepos.Close(); g.Close() }
	if cfg.PersonalAppID != 0 {
		if err = h.TeamRepos.EnablePersonalGitHub(registrations, g, cfg.ClientID, cfg.RedirectURI); err != nil {
			closeStores()
			h.TeamRepos = nil
			return nil, err
		}
	}
	return closeStores, nil
}
