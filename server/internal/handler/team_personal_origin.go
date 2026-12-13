package handler

import (
	"encoding/json"

	"github.com/multica-ai/multica/server/internal/attribution"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Wakeups and agent sends can both inherit direct human attribution. Only
// accept the authenticated member stamp on an original, self-owned turn.
func personalChatOrigin(t db.AgentTaskQueue) bool {
	if !t.ID.Valid || !t.InitiatorUserID.Valid || t.OriginatorUserID != t.InitiatorUserID ||
		!t.ChatSessionID.Valid || t.ChatInputTaskID != t.ID || t.Attempt != 1 ||
		!t.TriggerEvidenceKind.Valid || t.TriggerEvidenceKind.String != string(attribution.EvidenceChat) ||
		t.TriggerEvidenceRefID != t.ChatSessionID {
		return false
	}
	if t.IssueID.Valid || t.TriggerCommentID.Valid || t.CommentThreadID.Valid || t.WorkflowStep.Valid ||
		len(t.CoalescedCommentIds) != 0 || len(t.DeliveredCommentIds) != 0 ||
		t.DocID.Valid || t.DocThreadID.Valid || t.DocCommentID.Valid ||
		t.ChannelContextRevision.Valid || t.RegenerateQuickActionsFor.Valid ||
		t.DelegatedFromTaskID.Valid || t.ParentTaskID.Valid || t.RetryOfTaskID.Valid || t.RerunOfTaskID.Valid ||
		t.EscalationForTaskID.Valid || t.AutopilotRunID.Valid || t.RuleVersionID.Valid || t.FireAt.Valid ||
		t.SquadID.Valid || t.IsLeaderTask || len(t.RuntimeMcpOverlay) != 0 || len(t.RuntimeConnectedApps) != 0 {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(t.Context, &fields) != nil {
		return false
	}
	if fallback, ok := fields["team_fallback"]; ok {
		if string(fallback) != "true" {
			return false
		}
		delete(fields, "team_fallback")
	}
	var original string
	return len(fields) == 2 && string(fields["chat_input_actor_type"]) == `"member"` &&
		json.Unmarshal(fields["interactive_chat_task"], &original) == nil && original == uuidToString(t.ID)
}

func personalChatInput(t db.AgentTaskQueue, input []db.ChatMessage) bool {
	if len(input) != 1 {
		return false
	}
	m := input[0]
	return m.ID.Valid && m.TaskID == t.ID && m.ChatSessionID == t.ChatSessionID &&
		m.Role == "user" && m.MessageKind == protocol.ChatMessageKindMessage && !m.WakeupID.Valid &&
		!m.ChannelIngested && !m.ChannelContextRevision.Valid && !m.ChannelMediaPendingUntil.Valid &&
		!m.ChannelOutboundType.Valid && !m.ChannelOutboundInstallationID.Valid &&
		!m.ChannelOutboundChatID.Valid && len(m.ChannelOutboundMessageIds) == 0
}
