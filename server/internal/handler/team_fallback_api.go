package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type fallbackConfig struct {
	Version         int64              `json:"version"`
	Rows            []teamfallback.Row `json:"rows"`
	UnavailableRows int                `json:"unavailable_rows,omitempty"`
}

type fallbackRowsInput []teamfallback.Row

func (rows *fallbackRowsInput) UnmarshalJSON(data []byte) error {
	var input []map[string]*string
	if err := json.Unmarshal(data, &input); err != nil {
		return err
	}
	if len(input) < 1 || len(input) > 32 {
		return errFallbackInvalid
	}
	result := make(fallbackRowsInput, len(input))
	for i, row := range input {
		runtimeID, model, level := row["runtime_id"], row["model"], row["thinking_level"]
		if len(row) != 3 || runtimeID == nil || model == nil || level == nil {
			return errFallbackInvalid
		}
		result[i] = teamfallback.Row{RuntimeID: *runtimeID, Model: *model, ThinkingLevel: *level}
	}
	*rows = result
	return nil
}

func (h *Handler) requireFallbackSession(w http.ResponseWriter, r *http.Request) bool {
	if !h.FeatureFlags.IsEnabled(r.Context(), featureflags.TeamFallback, false) {
		http.NotFound(w, r)
		return false
	}
	if r.Header.Get("X-Actor-Source") != "" || middleware.IsPersonalAccessToken(r.Context()) {
		writeError(w, 403, "user session required")
		return false
	}
	return true
}

func (h *Handler) TeamFallbackConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !h.requireFallbackSession(w, r) {
		return
	}
	a, ok := h.loadAgentForUser(w, r, chi.URLParam(r, "agentId"))
	if !ok {
		return
	}
	if ws := r.Header.Get("X-Workspace-ID"); ws != "" && ws != uuidToString(a.WorkspaceID) {
		writeError(w, 404, "agent not found")
		return
	}
	if !h.canManageAgent(w, r, a) {
		return
	}
	var next fallbackConfig
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		var body struct {
			Version *int64            `json:"version"`
			Rows    fallbackRowsInput `json:"rows"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || body.Version == nil || *body.Version < 0 || len(body.Rows) == 0 {
			writeError(w, 400, "invalid fallback configuration")
			return
		}
		next.Version = *body.Version
		next.Rows = body.Rows
	default:
		writeError(w, 405, "method not allowed")
		return
	}
	h.updateAgentWithFallback(w, r, a, UpdateAgentRequest{}, nil, &next)
}

func readFallback(ctx context.Context, tx pgx.Tx, a db.Agent) (fallbackConfig, error) {
	var c fallbackConfig
	err := tx.QueryRow(ctx, `SELECT version,rows FROM team_agent_fallback WHERE workspace_id=$1 AND agent_id=$2`, a.WorkspaceID, a.ID).Scan(&c.Version, &c.Rows)
	if errors.Is(err, pgx.ErrNoRows) {
		return fallbackConfig{Rows: []teamfallback.Row{fallbackPrimary(a)}}, nil
	}
	if err == nil && (len(c.Rows) == 0 || c.Version < 1) {
		return c, errFallbackInvalid
	}
	return c, err
}

func saveFallback(ctx context.Context, tx pgx.Tx, a db.Agent, c *fallbackConfig) error {
	if fallbackPrimary(a) != c.Rows[0] {
		return errFallbackVersion
	}
	return tx.QueryRow(ctx, `INSERT INTO team_agent_fallback(workspace_id,agent_id,version,rows)
 VALUES ($1,$2,1,$3) ON CONFLICT (workspace_id,agent_id) DO UPDATE
 SET version=team_agent_fallback.version+1,rows=EXCLUDED.rows RETURNING version`, a.WorkspaceID, a.ID, c.Rows).Scan(&c.Version)
}

func fallbackAccessError(w http.ResponseWriter, err error) {
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, errFallbackWeb):
		writeFallbackWebRequired(w)
	case errors.Is(err, errFallbackVersion), errors.As(err, &pgErr) && pgErr.Code == "55P03":
		writeError(w, 409, errFallbackVersion.Error())
	case errors.Is(err, errFallbackForbidden), errors.Is(err, pgx.ErrNoRows):
		writeError(w, 403, errFallbackForbidden.Error())
	case errors.Is(err, errFallbackInvalid), errors.Is(err, errFallbackPortable):
		writeError(w, 400, err.Error())
	default:
		writeError(w, 500, "failed to access agent configuration")
	}
}

// Runtime teardown and revocation can already hold the runtime while
// waiting for the agent. Never wait in the opposite direction.
func lockFallbackRuntime(ctx context.Context, tx pgx.Tx, ws, id pgtype.UUID) error {
	var locked pgtype.UUID
	return tx.QueryRow(ctx, `SELECT id FROM agent_runtime WHERE workspace_id=$1 AND id=$2 FOR SHARE NOWAIT`, ws, id).Scan(&locked)
}

func fallbackMember(ctx context.Context, tx pgx.Tx, ws, user pgtype.UUID) (db.Member, error) {
	m := db.Member{WorkspaceID: ws, UserID: user}
	err := tx.QueryRow(ctx, `SELECT role FROM member WHERE workspace_id=$1 AND user_id=$2 FOR SHARE NOWAIT`, ws, user).Scan(&m.Role)
	if err == nil && !roleAllowed(m.Role, "owner", "admin", "member") {
		return m, errFallbackForbidden
	}
	return m, err
}

func (h *Handler) authorizeFallback(w http.ResponseWriter, r *http.Request, tx pgx.Tx, a db.Agent, actor db.Member, current fallbackConfig, next *fallbackConfig) bool {
	ctx := r.Context()
	if !fallbackManager(a, actor) || a.ArchivedAt.Valid || (a.PermissionMode == "private" && a.OwnerID != actor.UserID) {
		fallbackAccessError(w, errFallbackForbidden)
		return false
	}
	owner, err := fallbackMember(ctx, tx, a.WorkspaceID, a.OwnerID)
	if err != nil {
		fallbackAccessError(w, err)
		return false
	}
	q := h.Queries.WithTx(tx)
	targets := map[string]fallbackTarget{}
	reading := r.Method == http.MethodGet
	if reading {
		// Native runtime merges can change the primary without rewriting the saved list.
		next.Version = current.Version
		next.Rows = append([]teamfallback.Row{fallbackPrimary(a)}, current.Rows[1:]...)
	}
	for i, row := range next.Rows {
		if _, ok := targets[row.RuntimeID]; ok {
			continue
		}
		id, ok := parseUUIDOrBadRequest(w, row.RuntimeID, "runtime_id")
		if !ok {
			return false
		}
		var rt db.AgentRuntime
		err := lockFallbackRuntime(ctx, tx, a.WorkspaceID, id)
		if err == nil {
			rt, err = q.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{WorkspaceID: a.WorkspaceID, ID: id})
		}
		if err == nil && (!h.canUseRuntimeForAgent(r, actor, rt) || !service.RuntimeAllowsUser(rt, owner.UserID)) {
			err = errFallbackForbidden
		}
		if err != nil {
			if reading && i > 0 && (errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errFallbackForbidden)) {
				targets[row.RuntimeID] = fallbackTarget{}
				continue
			}
			fallbackAccessError(w, err)
			return false
		}
		target := fallbackTarget{runtime: rt}
		if !reading {
			if snapshot, _ := h.currentModelCatalog(ctx, row.RuntimeID, rt.Provider); snapshot != nil {
				target.models = snapshot.Models
			}
			// Qoder requires its own binding configuration and cannot run as an alternate.
			if rt.Provider == "qoder_cloud" && len(next.Rows) > 1 {
				fallbackAccessError(w, errFallbackInvalid)
				return false
			}
		}
		targets[row.RuntimeID] = target
	}
	if reading {
		visible := make([]teamfallback.Row, 0, len(next.Rows))
		for _, row := range next.Rows {
			if targets[row.RuntimeID].runtime.ID.Valid {
				visible = append(visible, row)
			}
		}
		next.UnavailableRows = len(next.Rows) - len(visible)
		next.Rows = visible
		return true
	}
	if old := uuidToString(a.RuntimeID); a.RuntimeID.Valid && !targets[old].runtime.ID.Valid && fallbackHasOverrides(a) {
		rt, err := q.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{WorkspaceID: a.WorkspaceID, ID: a.RuntimeID})
		if err != nil {
			fallbackAccessError(w, err)
			return false
		}
		targets[old] = fallbackTarget{runtime: rt}
	}
	if err := validateFallbackSave(a, actor, owner, current.Version, next.Version, next.Rows[0], next.Rows, targets); err != nil {
		fallbackAccessError(w, err)
		return false
	}
	return true
}
