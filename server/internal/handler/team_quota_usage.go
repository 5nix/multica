package handler

import (
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
)

type teamQuotaUsageRow struct {
	UserID       string `json:"user_id,omitempty"`
	UserName     string `json:"user_name,omitempty"`
	AgentID      string `json:"agent_id"`
	AgentName    string `json:"agent_name"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	Attribution  string `json:"attribution,omitempty"`
}

// GetTeamQuotaUsage aggregates recorded attempts without exposing task details.
// Trace only counted attempts back to a human request. UNION visits each
// (attempt, ancestor) once even if malformed links form a cycle.
func (h *Handler) GetTeamQuotaUsage(w http.ResponseWriter, r *http.Request) {
	member, ok := h.teamQuotaMember(w, r, true)
	if !ok {
		return
	}
	var runtimes, owners []pgtype.UUID
	var providers []string
	var starts []time.Time
	view, err := service.TeamQuotaView(r.Context(), h.Queries, h.TeamQuota, member.WorkspaceID)
	if err != nil {
		writeError(w, 500, "failed to load quota")
		return
	}
	for _, b := range view.Snapshot(member.WorkspaceID) {
		if b.ShareSummary {
			runtimes = append(runtimes, b.RuntimeID)
			owners = append(owners, b.SnapshotOwner)
			providers = append(providers, b.Provider)
			starts = append(starts, b.Since)
		}
	}
	if len(runtimes) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"usage": []teamQuotaUsageRow{}})
		return
	}

	rows, err := h.DB.Query(r.Context(), `
		WITH RECURSIVE attempts AS (
		    SELECT t.id, t.agent_id, SUM(tu.input_tokens) AS inputs, SUM(tu.output_tokens) AS outputs
		    FROM unnest($2::uuid[], $3::text[], $4::timestamptz[], $5::uuid[]) b(runtime_id, provider, since, owner_id)
		    JOIN agent_runtime rt ON rt.id = b.runtime_id AND rt.provider = b.provider
		        AND rt.workspace_id = $1 AND rt.owner_id = b.owner_id
		    JOIN agent_task_queue t ON t.runtime_id = rt.id
		    JOIN agent a ON a.id = t.agent_id AND a.workspace_id = $1
		    JOIN task_usage tu ON tu.task_id = t.id
		    WHERE COALESCE(t.started_at, t.dispatched_at, t.created_at)
		        BETWEEN GREATEST(b.since, now() - interval '720 hours') AND now()
		    GROUP BY t.id, t.agent_id
		), lineage(attempt_id, task_id) AS (
		    SELECT id, id FROM attempts
		    UNION
		    SELECT l.attempt_id, p.id
		    FROM lineage l
		    JOIN agent_task_queue c ON c.id = l.task_id
		    JOIN agent_task_queue p ON p.id = c.delegated_from_task_id
		    JOIN agent a ON a.id = p.agent_id AND a.workspace_id = $1
		    WHERE c.originator_source IN ('delegation', 'comment_source')
		      AND c.originator_user_id = CASE
		          WHEN p.originator_source IS NULL THEN p.initiator_user_id
		          WHEN p.originator_source = 'direct_human' THEN COALESCE(p.originator_user_id, p.initiator_user_id)
		          ELSE p.originator_user_id END
		), requests AS (
		    SELECT l.attempt_id, CASE WHEN t.originator_source IS NULL THEN t.initiator_user_id
		        ELSE COALESCE(t.originator_user_id, t.initiator_user_id) END AS user_id
		    FROM lineage l
		    JOIN agent_task_queue t ON t.id = l.task_id
		    WHERE t.originator_source = 'direct_human'
		       OR (t.originator_source IS NULL AND t.initiator_user_id IS NOT NULL)
		)
		SELECT COALESCE(m.user_id::text, ''), COALESCE(u.name, ''),
		       a.id::text, a.name, SUM(t.inputs)::bigint, SUM(t.outputs)::bigint,
		       CASE WHEN m.user_id IS NULL AND req.user_id IS NOT NULL THEN 'unattributed' ELSE '' END AS attribution
		FROM attempts t
		JOIN agent a ON a.id = t.agent_id AND a.workspace_id = $1
		LEFT JOIN requests req ON req.attempt_id = t.id
		LEFT JOIN member m ON m.workspace_id = $1 AND m.user_id = req.user_id
		LEFT JOIN "user" u ON u.id = m.user_id
		GROUP BY m.user_id, u.name, a.id, a.name, attribution
		ORDER BY m.user_id NULLS LAST, a.id, attribution`, member.WorkspaceID, runtimes, providers, starts, owners)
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
