package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/teamrepos"
)

type TeamRepoAdapter struct {
	h       *Handler
	catalog teamrepos.Catalog
	service *teamrepos.Service
	github  *personalGitHub
}

func (h *Handler) OpenTeamRepos(raw []byte, dir string) error {
	catalog, err := teamrepos.NewSynthetic(raw)
	if err != nil {
		return err
	}
	return h.OpenTeamRepoCatalog(catalog, dir)
}

// OpenTeamRepoCatalog installs the settings provider during server startup.
func (h *Handler) OpenTeamRepoCatalog(catalog teamrepos.Catalog, dir string) error {
	if catalog == nil {
		return teamrepos.ErrDenied
	}
	a := &TeamRepoAdapter{h: h, catalog: catalog}
	service, err := teamrepos.NewLocal(a, catalog, dir)
	if err != nil {
		return err
	}
	a.service = service
	h.TeamRepos = a
	return nil
}

func (a *TeamRepoAdapter) Close() error { return a.service.Close() }

type repoSessionKey struct{}

func (a *TeamRepoAdapter) Current(ctx context.Context, scope teamrepos.Scope) (teamrepos.Actor, error) {
	user, ok := ctx.Value(repoSessionKey{}).(teamrepos.Actor)
	if !ok || user.Workspace != scope.Workspace {
		return teamrepos.Actor{}, teamrepos.ErrDenied
	}
	m, err := a.h.getWorkspaceMember(ctx, user.User, user.Workspace)
	if err != nil {
		return teamrepos.Actor{}, teamrepos.ErrDenied
	}
	user.Admin = isWorkspaceAdmin(m)
	user.Member = user.Admin || m.Role == "member"
	actor, bound, _, ok := a.catalog.Manager(user, scope.InstallationID)
	if !ok || bound != scope {
		return teamrepos.Actor{}, teamrepos.ErrDenied
	}
	return actor, nil
}

type repoSettings struct {
	ManagedTasks       bool             `json:"managed_tasks"`
	ID                 int64            `json:"id"`
	Account            string           `json:"account"`
	Source             teamrepos.Source `json:"source"`
	All                bool             `json:"all"`
	GitHubInstallation bool             `json:"github_installation,omitempty"`
	InstallationAll    bool             `json:"installation_all"`
	Selected           []int64          `json:"selected"`
	Version            uint64           `json:"version"`
}

func teamRepoError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, teamrepos.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, "repository provider unavailable")
	case errors.Is(err, teamrepos.ErrExpand):
		writeJSON(w, 409, map[string]string{"error": "installation expansion required", "reason_code": "github_installation_expansion_required"})
	case errors.Is(err, teamrepos.ErrStale):
		writeError(w, 409, "repository settings changed")
	case errors.Is(err, teamrepos.ErrCursor):
		writeError(w, 400, "invalid cursor")
	default:
		writeError(w, 404, "installation or repository not found")
	}
}

func (h *Handler) TeamRepoRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	a := h.TeamRepos
	if a == nil || !h.FeatureFlags.IsEnabled(r.Context(), featureflags.TeamRepos, false) {
		http.NotFound(w, r)
		return
	}
	user, ok := h.teamRepoActor(w, r)
	if !ok {
		return
	}
	ctx := context.WithValue(r.Context(), repoSessionKey{}, user)
	param := chi.URLParam(r, "installationId")
	if param == "" && r.Method == http.MethodGet {
		list := []repoSettings{}
		_, github := a.catalog.(*teamrepos.GitHubCatalog)
		for _, id := range a.catalog.IDs() {
			_, scope, account, ok := a.catalog.Manager(user, id)
			if !ok {
				continue
			}
			policy, installation, err := a.service.Settings(ctx, scope)
			if errors.Is(err, teamrepos.ErrDenied) {
				continue
			}
			if err != nil {
				teamRepoError(w, err)
				return
			}
			list = append(list, repoSettings{
				ID: id, Account: account, Source: scope.Source, GitHubInstallation: github,
				ManagedTasks: h.TeamManaged != nil,
				All:          policy.All, InstallationAll: installation.All,
				Selected: append([]int64{}, policy.Selected...), Version: policy.Version,
			})
		}
		writeJSON(w, 200, map[string]any{"installations": list})
		return
	}
	id, err := strconv.ParseInt(param, 10, 64)
	_, scope, _, ok := a.catalog.Manager(user, id)
	if err != nil || strconv.FormatInt(id, 10) != param || !ok {
		teamRepoError(w, teamrepos.ErrDenied)
		return
	}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		page, next, err := a.service.Search(ctx, scope, q.Get("q"), q.Get("cursor"))
		if err != nil {
			teamRepoError(w, err)
			return
		}
		type candidate struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			ProjectURL string `json:"project_url,omitempty"`
		}
		repos := make([]candidate, 0, len(page))
		for _, repo := range page {
			repos = append(repos, candidate{ID: repo.ID, Name: repo.Name, ProjectURL: repo.ProjectURL})
		}
		writeJSON(w, 200, map[string]any{"repositories": repos, "next_cursor": next})
	case http.MethodPut:
		var body struct {
			ExpectedUserID *string          `json:"expected_user_id"`
			Version        *uint64          `json:"version"`
			Change         teamrepos.Change `json:"change"`
			IDs            []int64          `json:"ids"`
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		d.DisallowUnknownFields()
		if d.Decode(&body) != nil || d.Decode(new(any)) != io.EOF || body.Version == nil ||
			(body.Change != teamrepos.Select && body.Change != teamrepos.Enable && body.Change != teamrepos.Disable) ||
			(body.Change == teamrepos.Select) != (body.IDs != nil) {
			writeError(w, 400, "invalid repository change")
			return
		}
		if body.ExpectedUserID != nil && *body.ExpectedUserID != user.User {
			teamRepoError(w, teamrepos.ErrStale)
			return
		}
		token, err := a.service.Begin(ctx, scope, *body.Version, body.Change, body.IDs)
		if errors.Is(err, teamrepos.ErrExpand) {
			// Confirmation starts a fresh versioned PUT. Never retain an intent across the GitHub visit.
			if cancelErr := a.service.Finish(ctx, scope, token, false); cancelErr != nil {
				err = cancelErr
			}
		} else if err == nil {
			err = a.service.Finish(ctx, scope, token, true)
		}
		if err != nil {
			teamRepoError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func authenticatedTeamSession(r *http.Request) (string, string, bool) {
	raw, _ := sessionTokenFromRequest(r)
	claims, err := auth.ParseSessionToken(raw)
	sub, _ := claims["sub"].(string)
	sid, _ := claims["sid"].(string)
	if err != nil || sub == "" || sub != r.Header.Get("X-User-ID") || strings.TrimSpace(sid) == "" || auth.SessionExpiry(claims).IsZero() || r.Header.Get("X-Actor-Source") != "" || middleware.IsPersonalAccessToken(r.Context()) {
		return "", "", false
	}
	return sub, sid, true
}

// teamSession authenticates the caller independently of current membership.
// Withdrawal must remain possible after a resource or role is removed.
func (h *Handler) teamSession(w http.ResponseWriter, r *http.Request) (workspace, user, session string, ok bool) {
	sub, sid, valid := authenticatedTeamSession(r)
	if !valid {
		writeError(w, 403, "user session required")
		return "", "", "", false
	}
	ws := h.resolveWorkspaceID(r)
	if ws == "" {
		writeError(w, http.StatusBadRequest, "workspace_id is required")
		return "", "", "", false
	}
	if explicit := r.Header.Get("X-Workspace-ID"); explicit != "" && explicit != ws {
		writeError(w, http.StatusNotFound, "workspace not found")
		return "", "", "", false
	}
	return ws, sub, sid, true
}

func (h *Handler) teamRepoActor(w http.ResponseWriter, r *http.Request) (teamrepos.Actor, bool) {
	ws, _, sid, ok := h.teamSession(w, r)
	if !ok {
		return teamrepos.Actor{}, false
	}
	m, ok := h.requireWorkspaceMember(w, r, ws, "workspace not found")
	if !ok {
		return teamrepos.Actor{}, false
	}
	if !isWorkspaceAdmin(m) && m.Role != "member" {
		writeError(w, 403, "workspace member required")
		return teamrepos.Actor{}, false
	}
	user := teamrepos.Actor{Workspace: uuidToString(m.WorkspaceID), User: uuidToString(m.UserID), Session: sid, Member: true, Admin: isWorkspaceAdmin(m)}
	return user, true
}
