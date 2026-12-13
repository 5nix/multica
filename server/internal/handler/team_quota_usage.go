package handler

import (
	"net/http"

	"github.com/jackc/pgx/v5"
)

type teamQuotaUsageRow struct {
	UserID       string `json:"user_id,omitempty"`
	UserName     string `json:"user_name,omitempty"`
	AgentID      string `json:"agent_id"`
	AgentName    string `json:"agent_name"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
}

// GetTeamQuotaUsage aggregates recorded attempts without exposing task details.
// An autonomous trigger can have an authorizing principal or an accountable
// owner. Follow delegation only from a recorded human request in this workspace.
// UNION keeps each task unique even if a delegation link is malformed.
func (h *Handler) GetTeamQuotaUsage(w http.ResponseWriter, r *http.Request) {
	member, ok := h.teamQuotaMember(w, r, true)
	if !ok {
		return
	}
	rows, err := h.DB.Query(r.Context(), `
		WITH RECURSIVE tasks AS (
		    SELECT t.id, t.agent_id, t.initiator_user_id, t.originator_user_id,
		           t.originator_source, t.delegated_from_task_id
		    FROM agent_task_queue t
		    JOIN agent a ON a.id = t.agent_id
		    WHERE a.workspace_id = $1
		), requests(task_id, user_id) AS (
		    SELECT t.id, CASE WHEN t.originator_source IS NULL THEN t.initiator_user_id
		                      ELSE COALESCE(t.originator_user_id, t.initiator_user_id) END
		    FROM tasks t
		    WHERE t.originator_source = 'direct_human'
		       OR (t.originator_source IS NULL AND t.initiator_user_id IS NOT NULL)
		    UNION
		    SELECT t.id, parent.user_id
		    FROM requests parent
		    JOIN tasks t ON t.delegated_from_task_id = parent.task_id
		       AND t.originator_user_id = parent.user_id
		    WHERE t.originator_source IN ('delegation', 'comment_source')
		)
		SELECT COALESCE(m.user_id::text, ''), COALESCE(u.name, ''),
		       a.id::text, a.name, SUM(tu.input_tokens)::bigint, SUM(tu.output_tokens)::bigint
		FROM agent a
		JOIN tasks t ON t.agent_id = a.id
		JOIN task_usage tu ON tu.task_id = t.id
		LEFT JOIN requests req ON req.task_id = t.id
		LEFT JOIN member m ON m.workspace_id = a.workspace_id AND m.user_id = req.user_id
		LEFT JOIN "user" u ON u.id = m.user_id
		WHERE a.workspace_id = $1
		GROUP BY m.user_id, u.name, a.id, a.name
		ORDER BY m.user_id NULLS LAST, a.id`, member.WorkspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load team usage")
		return
	}
	usage, err := pgx.CollectRows(rows, pgx.RowToStructByPos[teamQuotaUsageRow])
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load team usage")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"usage": usage})
}
