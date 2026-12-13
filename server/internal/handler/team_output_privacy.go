package handler

import (
	"net/http"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func isChatAttachment(att db.Attachment) bool {
	return att.ChatSessionID.Valid || att.ChatMessageID.Valid || att.TaskID.Valid
}

// A task token represents the runtime owner, who may be a different person
// from the creator. Only the active run's own session grants it read access.
func (h *Handler) canAccessChatAttachment(r *http.Request, att db.Attachment) bool {
	if !att.ChatSessionID.Valid {
		return false
	}
	if isTaskTokenRequest(r) {
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.Header.Get("X-Workspace-ID") != uuidToString(att.WorkspaceID) {
			return false
		}
		taskID := parseUUIDOrInvalid(r.Header.Get("X-Task-ID"))
		if !taskID.Valid {
			return false
		}
		task, err := h.Queries.GetAgentTaskInWorkspace(r.Context(), db.GetAgentTaskInWorkspaceParams{ID: taskID, WorkspaceID: att.WorkspaceID})
		return err == nil && (task.Status == "dispatched" || task.Status == "running") && task.ChatSessionID == att.ChatSessionID && uuidToString(task.AgentID) == r.Header.Get("X-Agent-ID")
	}
	user := requestUserID(r)
	if user == "" || r.Header.Get("X-Actor-Source") != "" {
		return false
	}
	session, err := h.Queries.GetPublicChatSessionInWorkspace(r.Context(), db.GetPublicChatSessionInWorkspaceParams{ID: att.ChatSessionID, WorkspaceID: att.WorkspaceID})
	if err != nil || uuidToString(session.CreatorID) != user {
		return false
	}
	agent, err := h.Queries.GetAgent(r.Context(), session.AgentID)
	return err == nil && agent.WorkspaceID == att.WorkspaceID && h.canAccessPrivateAgent(r.Context(), agent, "member", user, uuidToString(att.WorkspaceID))
}
