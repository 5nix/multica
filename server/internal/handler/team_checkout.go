package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/teamrepos"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Only an authenticated picker confirmation may add this binding. Ordinary
// resource_ref validation drops client-supplied IDs, including on updates.
type sharedGitHubRef struct {
	githubRepoRef
	RepositoryID int64                `json:"shared_repository_id,omitempty"`
	PublishMode  protocol.PublishMode `json:"shared_publish_mode,omitempty"`
	BranchPush   bool                 `json:"shared_branch_push,omitempty"`
}

func (ref sharedGitHubRef) policy() protocol.PublishMode {
	if ref.PublishMode != "" {
		return ref.PublishMode
	}
	if ref.BranchPush {
		return protocol.PublishBranch
	}
	return protocol.PublishLocal
}

func (h *Handler) teamCheckoutEnabled(ctx context.Context) bool {
	return h.TeamRepos != nil && h.TeamRepos.github != nil && h.FeatureFlags.IsEnabled(ctx, featureflags.TeamRepos, false)
}

func (h *Handler) checkoutRegistration(ctx context.Context, workspace, user pgtype.UUID) (teamrepos.GitHubRegistration, error) {
	denied := teamrepos.GitHubRegistration{}
	if !user.Valid || !h.teamCheckoutEnabled(ctx) {
		return denied, teamrepos.ErrDenied
	}
	u, err := h.Queries.GetUser(ctx, user)
	if err != nil || !u.GithubUserID.Valid {
		return denied, teamrepos.ErrDenied
	}
	member, err := h.getWorkspaceMember(ctx, uuidToString(user), uuidToString(workspace))
	if err != nil || (!isWorkspaceAdmin(member) && member.Role != "member") {
		return denied, teamrepos.ErrDenied
	}
	for _, reg := range h.TeamRepos.github.grants.Registrations() {
		if reg.Source == teamrepos.Personal && reg.Workspace == uuidToString(workspace) && reg.User == uuidToString(user) && reg.AccountID == u.GithubUserID.Int64 && strconv.FormatInt(reg.AppID, 10) == strings.TrimSpace(os.Getenv("GITHUB_APP_ID")) {
			return reg, nil
		}
	}
	return denied, teamrepos.ErrDenied
}

func (h *Handler) shareSelectedRepository(r *http.Request, workspace pgtype.UUID, raw []byte, id int64, mode protocol.PublishMode) ([]byte, error) {
	sub, _, ok := authenticatedTeamSession(r)
	user, err := parseStrictUUID(sub)
	if !ok || err != nil {
		return nil, teamrepos.ErrDenied
	}
	ctx := r.Context()
	reg, err := h.checkoutRegistration(ctx, workspace, user)
	if err != nil {
		return nil, err
	}
	ws, err := h.Queries.GetWorkspace(ctx, workspace)
	if err != nil || !githubFeaturesEnabled(ws) {
		return nil, teamrepos.ErrDenied
	}
	repos, err := h.TeamRepos.service.SelectedRepositories(ctx, reg.Principal)
	if err != nil {
		return nil, err
	}
	var ref githubRepoRef
	if json.Unmarshal(raw, &ref) != nil {
		return nil, teamrepos.ErrDenied
	}
	for _, repo := range repos {
		if repo.ID == id && repo.ProjectURL == ref.URL {
			return json.Marshal(sharedGitHubRef{githubRepoRef: ref, RepositoryID: id, BranchPush: mode.Allows(protocol.PublishBranch), PublishMode: mode})
		}
	}
	return nil, teamrepos.ErrDenied
}

// The server derives the audience from the live task. Neither a pasted URL
// nor a project attached after dispatch can turn a DM into a project grant.
func (h *Handler) checkoutSource(ctx context.Context, t db.AgentTaskQueue, ws pgtype.UUID, req protocol.TaskCheckoutRequest) (pgtype.UUID, int64, error) {
	deny := func() (pgtype.UUID, int64, error) { return pgtype.UUID{}, 0, teamrepos.ErrDenied }
	if t.Status != "running" || !t.DispatchedAt.Valid || req.RuntimeID != uuidToString(t.RuntimeID) || req.DispatchedAt != t.DispatchedAt.Time.UTC().Format(time.RFC3339Nano) {
		return deny()
	}
	if err := h.TaskService.CheckRepositorySource(ctx, h.Queries, t, ws); err != nil {
		return deny()
	}
	var project pgtype.UUID
	if t.ChatSessionID.Valid {
		chat, err := h.Queries.GetChatSession(ctx, t.ChatSessionID)
		if err != nil || chat.WorkspaceID != ws {
			return deny()
		}
		project = chat.ProjectID
		if !project.Valid {
			if req.ProjectID != "" || req.ResourceID != "" || t.IssueID.Valid || t.AutopilotRunID.Valid || t.RegenerateQuickActionsFor.Valid {
				return deny()
			}
			rt, err := h.Queries.GetAgentRuntime(ctx, t.RuntimeID)
			if err != nil || rt.OwnerID != chat.CreatorID || rt.WorkspaceID != ws {
				return deny()
			}
			if _, err := h.Queries.GetChannelTaskDelivery(ctx, t.ID); !errors.Is(err, pgx.ErrNoRows) {
				return deny()
			}
			return chat.CreatorID, 0, nil
		}
	} else if t.IssueID.Valid || t.AutopilotRunID.Valid {
		projects, err := projectaccess.TaskProjects(ctx, h.Queries, t)
		if err != nil || len(projects) != 1 {
			return deny()
		}
		project = projects[0]
	} else {
		var input struct {
			Type      string `json:"type"`
			ProjectID string `json:"project_id"`
		}
		if json.Unmarshal(t.Context, &input) != nil || input.Type != "quick_create" {
			return deny()
		}
		project, _ = parseStrictUUID(input.ProjectID)
	}
	if !project.Valid || req.ProjectID != uuidToString(project) || req.URL == "" || req.ResourceID == "" {
		return deny()
	}
	rows, err := h.Queries.ListProjectResourcesInWorkspace(ctx, db.ListProjectResourcesInWorkspaceParams{WorkspaceID: ws, ProjectID: project})
	if err != nil {
		return deny()
	}
	for _, row := range rows {
		var ref sharedGitHubRef
		if row.ResourceType == "github_repo" && uuidToString(row.ID) == req.ResourceID && json.Unmarshal(row.ResourceRef, &ref) == nil && ref.RepositoryID > 0 && ref.URL == req.URL && (!req.Push || ref.policy().Allows(req.PublishMode)) {
			return row.CreatedBy, ref.RepositoryID, nil
		}
	}
	return deny()
}

func (h *Handler) TaskGitHubCheckout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	ctx := r.Context()
	if !h.teamCheckoutEnabled(ctx) {
		http.NotFound(w, r)
		return
	}
	task, wsID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	var req protocol.TaskCheckoutRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req) != nil {
		writeError(w, 400, "invalid checkout request")
		return
	}
	if req.PublishMode != "" && (!req.Push || !protocol.PublishMain.Allows(req.PublishMode)) {
		writeError(w, 400, "invalid publish operation")
		return
	}
	if req.Push && req.URL == "" {
		writeError(w, 400, "branch push requires a repository")
		return
	}
	ws, err := h.Queries.GetWorkspace(ctx, parseUUID(wsID))
	if err != nil || !githubFeaturesEnabled(ws) {
		http.NotFound(w, r)
		return
	}
	user, repoID, err := h.checkoutSource(ctx, task, ws.ID, req)
	if err != nil {
		teamRepoError(w, err)
		return
	}
	reg, err := h.checkoutRegistration(ctx, ws.ID, user)
	if err != nil {
		teamRepoError(w, err)
		return
	}
	var result protocol.TaskCheckoutResponse
	if repoID == 0 {
		repos, err := h.TeamRepos.service.SelectedRepositories(ctx, reg.Principal)
		if err != nil {
			teamRepoError(w, err)
			return
		}
		for _, repo := range repos {
			if req.URL == "" {
				result.URLs = append(result.URLs, repo.ProjectURL)
			} else if repo.ProjectURL == req.URL {
				repoID = repo.ID
			}
		}
		if req.URL == "" {
			writeJSON(w, 200, result)
			return
		}
	}
	owner, name, valid := parseGitHubOwnerRepo(req.URL)
	if !valid || repoID <= 0 || !strings.EqualFold(req.URL, "https://github.com/"+owner+"/"+name) {
		http.NotFound(w, r)
		return
	}
	jwt, err := signGitHubAppJWT(time.Now())
	if err != nil || jwt == "" {
		teamRepoError(w, teamrepos.ErrUnavailable)
		return
	}
	// Write access is requested by the daemon only for a separate push
	// operation. Never upgrade a clone, fetch or discovery request.
	permissions := map[string]string{"contents": "read", "metadata": "read"}
	if req.Push {
		permissions["contents"] = "write"
		result.PublishMode = req.PublishMode
		if req.PublishMode.NeedsPR() {
			permissions["pull_requests"] = "write"
		}
		result.Branch = "multica/" + uuidToString(task.ID)
		if req.PublishMode == protocol.PublishMain {
			result.Branch = "main"
		}
	}
	result.Token, err = requestBoundRepositoryToken(ctx, jwt, reg.InstallationID, owner, name, permissions, repoID)
	if err != nil {
		teamRepoError(w, teamrepos.ErrUnavailable)
		return
	}
	writeJSON(w, 200, result)
}
