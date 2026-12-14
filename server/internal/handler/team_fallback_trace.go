package handler

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

type fallbackTraceSelection struct {
	Row           int32  `json:"row"`
	Name          string `json:"name"`
	CustomName    string `json:"custom_name,omitempty"`
	Model         string `json:"model"`
	ThinkingLevel string `json:"thinking_level"`
}

type fallbackTraceAttempt struct {
	Attempt           int32                   `json:"attempt"`
	Status            string                  `json:"status"`
	Waiting           bool                    `json:"waiting"`
	WaitingForUpgrade bool                    `json:"waiting_for_upgrade,omitempty"`
	Reason            string                  `json:"reason,omitempty"`
	Selection         *fallbackTraceSelection `json:"selection,omitempty"`
}

// GetTeamFallbackTrace reads the requested run first, then only its explicit
// retry predecessors. Never infer a path from the agent's current settings.
func (h *Handler) GetTeamFallbackTrace(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !h.requireFallbackSession(w, r) {
		return
	}
	ws := h.resolveWorkspaceID(r)
	if header := r.Header.Get("X-Workspace-ID"); header != "" && header != ws {
		writeError(w, 404, "task not found")
		return
	}
	member, ok := h.requireWorkspaceRole(w, r, ws, "task not found", "owner", "admin", "member")
	if !ok {
		return
	}
	ctx := middleware.SetMemberContext(r.Context(), ws, member)
	r = r.WithContext(ctx)
	attempts := []fallbackTraceAttempt{}
	var current db.AgentTaskQueue
	var route db.TeamTaskFallback
	const limit = 8
	for len(attempts) < limit {
		task, ok := h.loadTaskForUser(w, r)
		if !ok {
			return
		}
		if !service.IsTeamFallbackTask(task) {
			break
		}
		f, err := h.Queries.GetTeamTaskFallback(ctx, db.GetTeamTaskFallbackParams{TaskID: task.ID, AgentID: task.AgentID})
		if err != nil && !isNotFound(err) {
			writeError(w, 500, "failed to load run details")
			return
		}
		if err != nil || f.WorkspaceID != member.WorkspaceID || !f.RootTaskID.Valid {
			break
		}
		if len(attempts) > 0 && (task.AgentID != current.AgentID || task.Attempt != current.Attempt-1 ||
			task.IssueID != current.IssueID || task.ChatSessionID != current.ChatSessionID || task.DocID != current.DocID ||
			f.RootTaskID != route.RootTaskID || f.Version != route.Version || f.OwnerID != route.OwnerID) {
			break
		}
		entry := fallbackTraceAttempt{Attempt: task.Attempt, Status: task.Status, Waiting: f.Waiting}
		// A waiting route holds a placeholder for recovery, not a selection.
		if !f.Waiting {
			entry.Selection = h.fallbackTraceSelection(r, member, task, f)
			entry.WaitingForUpgrade = entry.Selection != nil && service.WaitingForProjectUpgrade(task, f)
			if entry.Selection != nil && task.Status == "failed" && task.FailureReason.Valid {
				entry.Reason = fallbackTraceReason(task)
			}
		}
		attempts = append(attempts, entry)
		if len(attempts) == limit || task.ID == f.RootTaskID || task.Attempt <= 1 || !task.RetryOfTaskID.Valid || task.RetryOfTaskID != task.ParentTaskID {
			break
		}
		current, route = task, f
		params := chi.NewRouteContext()
		params.URLParams.Add("taskId", uuidToString(task.RetryOfTaskID))
		r = r.WithContext(context.WithValue(ctx, chi.RouteCtxKey, params))
	}
	writeJSON(w, 200, map[string]any{"attempts": attempts})
}

func (h *Handler) fallbackTraceSelection(r *http.Request, member db.Member, task db.AgentTaskQueue, f db.TeamTaskFallback) *fallbackTraceSelection {
	var rows []struct {
		teamfallback.Row
		Provider     string `json:"provider"`
		RuntimeOwner string `json:"runtime_owner"`
		Blocked      bool   `json:"blocked"`
	}
	if !task.RuntimeID.Valid || json.Unmarshal(f.Candidates, &rows) != nil || f.RowIndex < 0 || int(f.RowIndex) >= len(rows) {
		return nil
	}
	row := rows[f.RowIndex]
	if row.Blocked || row.RuntimeID != uuidToString(task.RuntimeID) {
		return nil
	}
	rt, err := h.Queries.GetAgentRuntimeForWorkspace(r.Context(), db.GetAgentRuntimeForWorkspaceParams{ID: task.RuntimeID, WorkspaceID: member.WorkspaceID})
	if err != nil || row.Provider != rt.Provider || row.RuntimeOwner != uuidToString(rt.OwnerID) || !h.canUseRuntimeForAgent(r, member, rt) {
		return nil
	}
	return &fallbackTraceSelection{Row: f.RowIndex + 1, Name: rt.Name, CustomName: rt.CustomName.String, Model: row.Model, ThinkingLevel: row.ThinkingLevel}
}

// The route reason can describe a predecessor. Only classify this task's failure.
func fallbackTraceReason(task db.AgentTaskQueue) string {
	switch taskfailure.Reason(task.FailureReason.String) {
	case taskfailure.ReasonAgentProviderQuotaLimit, "provider_quota_limit":
		return "quota"
	case taskfailure.ReasonRuntimeOffline, "offline":
		return "offline"
	case "login_expired":
		if !task.StartedAt.Valid {
			return "login_expired"
		}
	case taskfailure.ReasonAgentProviderNetwork, taskfailure.ReasonAgentProviderServerError, taskfailure.ReasonAgentProviderCapacityOrRateLimit:
		return "transient"
	}
	return ""
}
