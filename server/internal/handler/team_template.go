package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type templateRow struct {
	teamfallback.Row
	RuntimeName string `json:"runtime_name"`
}
type templateSnapshot struct {
	Version      int64         `json:"version"`
	Approved     bool          `json:"approved"`
	Eligible     bool          `json:"eligible"`
	Fingerprint  string        `json:"fingerprint,omitempty"`
	Instructions string        `json:"instructions,omitempty"`
	Rows         []templateRow `json:"rows,omitempty"`
}

// A review covers only the portable instruction text and ordered choices.
// Never serialize the source agent, its secrets, or an inaccessible row.
func (h *Handler) templatePreview(ctx context.Context, tx pgx.Tx, a db.Agent, viewer pgtype.UUID) (templateSnapshot, error) {
	var empty templateSnapshot
	if a.Kind != "user" || a.SystemKey.String != "" || a.ArchivedAt.Valid || a.PermissionMode != "public_to" || fallbackHasOverrides(a) || strings.TrimSpace(a.Instructions) == "" {
		return empty, nil
	}
	if _, err := fallbackMember(ctx, tx, a.WorkspaceID, a.OwnerID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errFallbackForbidden) {
			return empty, nil
		}
		return empty, err
	}
	q := h.Queries.WithTx(tx)
	skills, err := q.ListAgentSkills(ctx, a.ID)
	if err != nil || len(skills) > 0 {
		return empty, err
	}
	c, err := readFallback(ctx, tx, a)
	if err != nil || len(c.Rows) > 32 || c.Rows[0] != fallbackPrimary(a) {
		return empty, err
	}
	s := templateSnapshot{Eligible: true, Instructions: a.Instructions}
	type binding struct {
		Owner            pgtype.UUID
		Provider, Daemon string
	}
	var bindings []binding
	for _, row := range c.Rows {
		id, err := util.ParseUUID(row.RuntimeID)
		if err != nil {
			return empty, nil
		}
		if err := lockFallbackRuntime(ctx, tx, a.WorkspaceID, id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return empty, nil
			}
			return empty, err
		}
		rt, err := q.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{WorkspaceID: a.WorkspaceID, ID: id})
		if err != nil {
			return empty, err
		}
		if rt.ProfileID.Valid || rt.Provider == "qoder_cloud" || strings.TrimSpace(rt.Name) == "" ||
			!service.RuntimeAllowsUser(rt, a.OwnerID) || !service.RuntimeAllowsUser(rt, viewer) {
			return empty, nil
		}
		s.Rows = append(s.Rows, templateRow{Row: row, RuntimeName: rt.Name})
		bindings = append(bindings, binding{rt.OwnerID, rt.Provider, rt.DaemonID.String})
	}
	data, err := json.Marshal([]any{"template-v1", a.WorkspaceID, a.ID, a.OwnerID, a.UpdatedAt.Time.UnixMicro(), a.MaxConcurrentTasks, c.Version, s.Instructions, s.Rows, bindings})
	if err != nil {
		return empty, err
	}
	digest := sha256.Sum256(data)
	s.Fingerprint = hex.EncodeToString(digest[:])
	return s, nil
}

func templateReviewer(ctx context.Context, tx pgx.Tx, review db.TeamTemplateReview) bool {
	m, err := fallbackMember(ctx, tx, review.WorkspaceID, review.ReviewedBy)
	return err == nil && isWorkspaceAdmin(m)
}

func (h *Handler) TeamTemplate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	ctx := r.Context()
	if !h.FeatureFlags.IsEnabled(ctx, featureflags.TeamTemplates, false) {
		http.NotFound(w, r)
		return
	}
	actor, ok := h.teamRepoActor(w, r)
	if !ok {
		return
	}
	if !actor.Admin {
		writeError(w, 403, "administrator required")
		return
	}
	source, ok := h.loadAgentForUser(w, r, chi.URLParam(r, "agentId"))
	if !ok || !h.canManageAgent(w, r, source) {
		return
	}
	var change struct {
		Version        *int64 `json:"version"`
		Approved       *bool  `json:"approved"`
		ExpectedUserID string `json:"expected_user_id"`
		Fingerprint    string `json:"fingerprint"`
	}
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&change) != nil || dec.Decode(new(any)) != io.EOF || change.Version == nil || *change.Version < 0 || change.Approved == nil ||
			(*change.Approved && len(change.Fingerprint) != 64) || (!*change.Approved && change.Fingerprint != "") {
			writeError(w, 400, "invalid review")
			return
		}
		if change.ExpectedUserID != actor.User {
			writeError(w, 403, "session changed")
			return
		}
	default:
		writeError(w, 405, "method not allowed")
		return
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, 503, "review unavailable")
		return
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)
	a, err := q.GetAgentForUpdate(ctx, source.ID)
	if err != nil || a.WorkspaceID != source.WorkspaceID || a.Kind != "user" || (a.PermissionMode != "public_to" && uuidToString(a.OwnerID) != actor.User) {
		writeError(w, 404, "agent not found")
		return
	}
	reviewer, err := fallbackMember(ctx, tx, a.WorkspaceID, parseUUID(actor.User))
	if err != nil || !isWorkspaceAdmin(reviewer) {
		writeError(w, 403, "administrator required")
		return
	}
	review, err := q.GetTeamTemplateReview(ctx, db.GetTeamTemplateReviewParams{WorkspaceID: a.WorkspaceID, AgentID: a.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 503, "review unavailable")
		return
	}
	if change.Version != nil && *change.Version != review.Version {
		writeError(w, 409, "review changed")
		return
	}
	if change.Approved == nil || *change.Approved {
		s, err := h.templatePreview(ctx, tx, a, reviewer.UserID)
		if err != nil {
			writeError(w, 503, "review unavailable")
			return
		}
		if change.Approved == nil {
			s.Version = review.Version
			s.Approved = s.Eligible && s.Fingerprint == review.Fingerprint && templateReviewer(ctx, tx, review)
			writeJSON(w, 200, s)
			return
		}
		if !s.Eligible || s.Fingerprint != change.Fingerprint {
			writeError(w, 409, "template changed")
			return
		}
	}
	err = q.RecordTeamTemplateReview(ctx, db.RecordTeamTemplateReviewParams{WorkspaceID: a.WorkspaceID, AgentID: a.ID, ReviewedBy: reviewer.UserID, Fingerprint: change.Fingerprint})
	if err != nil || tx.Commit(ctx) != nil {
		writeError(w, 503, "review unavailable")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
