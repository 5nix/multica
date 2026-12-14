package handler

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/multica-ai/multica/server/internal/attribution"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func isChatAttachment(att db.Attachment) bool {
	return att.ChatSessionID.Valid || att.ChatMessageID.Valid || att.TaskID.Valid
}

// A task token represents the runtime owner, who may be a different person
// from the creator. Session membership alone cannot identify the current turn.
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
		if err != nil || (task.Status != "dispatched" && task.Status != "running") ||
			task.ChatSessionID != att.ChatSessionID || uuidToString(task.AgentID) != r.Header.Get("X-Agent-ID") ||
			att.IssueID.Valid || att.CommentID.Valid || att.SourceContextID.Valid {
			return false
		}
		session, err := h.Queries.GetChatSessionInWorkspace(r.Context(), db.GetChatSessionInWorkspaceParams{ID: att.ChatSessionID, WorkspaceID: att.WorkspaceID})
		if err != nil || session.AgentID != task.AgentID || task.IssueID.Valid || task.DocID.Valid || task.RegenerateQuickActionsFor.Valid {
			return false
		}
		if att.TaskID.Valid {
			return att.TaskID == task.ID && att.UploaderType == "agent" && att.UploaderID == task.AgentID && !att.ChatMessageID.Valid
		}
		if !att.ChatMessageID.Valid || att.UploaderType != "member" || att.UploaderID != session.CreatorID || !task.ChatInputTaskID.Valid {
			return false
		}
		return h.canReadChatInputAttachment(r.Context(), task, session, att)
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

func (h *Handler) canReadChatInputAttachment(ctx context.Context, task db.AgentTaskQueue, session db.ChatSession, att db.Attachment) bool {
	// Retries inherit the root batch, including guidance sent during a retry.
	// A batch id alone cannot authorize a different turn in the same session.
	for {
		var source struct {
			Actor string `json:"chat_input_actor_type"`
		}
		if task.IssueID.Valid || task.DocID.Valid || task.ChannelContextRevision.Valid || task.RegenerateQuickActionsFor.Valid ||
			task.DelegatedFromTaskID.Valid || task.RerunOfTaskID.Valid || task.AutopilotRunID.Valid ||
			task.OriginatorUserID != session.CreatorID || task.OriginatorSource.String != string(attribution.SourceDirectHuman) ||
			task.TriggerEvidenceKind.String != string(attribution.EvidenceChat) || task.TriggerEvidenceRefID != session.ID ||
			json.Unmarshal(task.Context, &source) != nil || source.Actor != "member" {
			return false
		}
		if task.ID == task.ChatInputTaskID {
			break
		}
		if task.Attempt <= 1 || !task.RetryOfTaskID.Valid || task.ParentTaskID != task.RetryOfTaskID {
			return false
		}
		parent, err := h.Queries.GetAgentTaskInWorkspace(ctx, db.GetAgentTaskInWorkspaceParams{ID: task.RetryOfTaskID, WorkspaceID: att.WorkspaceID})
		if err != nil || parent.Status != "failed" || parent.Attempt != task.Attempt-1 || parent.ChatInputTaskID != task.ChatInputTaskID ||
			parent.ChatSessionID != session.ID || parent.AgentID != session.AgentID {
			return false
		}
		task = parent
	}
	if task.Attempt != 1 || task.ParentTaskID.Valid || task.RetryOfTaskID.Valid || task.InitiatorUserID != session.CreatorID {
		return false
	}
	message, err := h.Queries.GetChatMessage(ctx, att.ChatMessageID)
	return err == nil && personalChatInput(task, []db.ChatMessage{message})
}
