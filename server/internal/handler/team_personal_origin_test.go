package handler

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

func TestTeamPersonalOrigin(t *testing.T) {
	id, user, session, other := dbid.NewV7(), dbid.NewV7(), dbid.NewV7(), dbid.NewV7()
	direct := db.AgentTaskQueue{
		ID: id, Attempt: 1, ChatSessionID: session, ChatInputTaskID: id,
		InitiatorUserID: user, OriginatorUserID: user,
		OriginatorSource:    pgtype.Text{String: "direct_human", Valid: true},
		TriggerEvidenceKind: pgtype.Text{String: "chat", Valid: true}, TriggerEvidenceRefID: session,
		Context: []byte(`{"chat_input_actor_type":"member","interactive_chat_task":"` + uuidToString(id) + `"}`),
	}
	if !personalChatOrigin(direct) {
		t.Fatal("rejected original member chat")
	}
	routed := direct
	routed.Context = []byte(`{"chat_input_actor_type":"member","interactive_chat_task":"` + uuidToString(id) + `","team_fallback":true}`)
	if !personalChatOrigin(routed) {
		t.Fatal("rejected routed member chat")
	}
	for name, change := range map[string]func(*db.AgentTaskQueue){
		"copied context":   func(q *db.AgentTaskQueue) { q.ID = other; q.ChatInputTaskID = other },
		"unstamped member": func(q *db.AgentTaskQueue) { q.Context = []byte(`{"chat_input_actor_type":"member"}`) },
		"missing sender":   func(q *db.AgentTaskQueue) { q.Context = nil },
		"malformed":        func(q *db.AgentTaskQueue) { q.Context = []byte("{") },
		"agent":            func(q *db.AgentTaskQueue) { q.Context = []byte(`{"chat_input_actor_type":"agent"}`) },
		"mixed context": func(q *db.AgentTaskQueue) {
			q.Context = []byte(`{"chat_input_actor_type":"member","type":"quick_create"}`)
		},
		"missing evidence": func(q *db.AgentTaskQueue) { q.TriggerEvidenceKind.Valid = false },
		"wrong evidence":   func(q *db.AgentTaskQueue) { q.TriggerEvidenceKind.String = "rerun" },
		"wrong session":    func(q *db.AgentTaskQueue) { q.TriggerEvidenceRefID = other },
		"different user":   func(q *db.AgentTaskQueue) { q.OriginatorUserID = other },
		"delegated":        func(q *db.AgentTaskQueue) { q.DelegatedFromTaskID = other },
		"channel":          func(q *db.AgentTaskQueue) { q.ChannelContextRevision.Valid = true },
		"automation":       func(q *db.AgentTaskQueue) { q.AutopilotRunID = other },
		"rule":             func(q *db.AgentTaskQueue) { q.RuleVersionID = other },
		"rerun":            func(q *db.AgentTaskQueue) { q.RerunOfTaskID = other },
		"retry":            func(q *db.AgentTaskQueue) { q.RetryOfTaskID = other },
		"later attempt":    func(q *db.AgentTaskQueue) { q.Attempt++ },
		"inherited input":  func(q *db.AgentTaskQueue) { q.ChatInputTaskID = other },
		"child":            func(q *db.AgentTaskQueue) { q.ParentTaskID = other },
		"escalation":       func(q *db.AgentTaskQueue) { q.EscalationForTaskID = other },
		"quick actions":    func(q *db.AgentTaskQueue) { q.RegenerateQuickActionsFor = other },
		"comment":          func(q *db.AgentTaskQueue) { q.TriggerCommentID = other },
		"merged":           func(q *db.AgentTaskQueue) { q.CoalescedCommentIds = []pgtype.UUID{other} },
		"scheduled":        func(q *db.AgentTaskQueue) { q.FireAt.Valid = true },
	} {
		t.Run(name, func(t *testing.T) {
			q := direct
			change(&q)
			if personalChatOrigin(q) {
				t.Fatal("accepted indirect or unverified task")
			}
		})
	}

	msg := db.ChatMessage{ID: dbid.NewV7(), Role: "user", TaskID: id, ChatSessionID: session, MessageKind: "message"}
	if !personalChatInput(direct, []db.ChatMessage{msg}) || personalChatInput(direct, nil) || personalChatInput(direct, []db.ChatMessage{msg, msg}) {
		t.Fatal("expected exactly one original input")
	}
	for name, change := range map[string]func(*db.ChatMessage){
		"wakeup":         func(m *db.ChatMessage) { m.WakeupID = other },
		"system input":   func(m *db.ChatMessage) { m.MessageKind = "wakeup" },
		"other session":  func(m *db.ChatMessage) { m.ChatSessionID = other },
		"other input":    func(m *db.ChatMessage) { m.TaskID = other },
		"channel input":  func(m *db.ChatMessage) { m.ChannelIngested = true },
		"channel output": func(m *db.ChatMessage) { m.ChannelOutboundInstallationID = other },
	} {
		t.Run(name, func(t *testing.T) {
			m := msg
			change(&m)
			if personalChatInput(direct, []db.ChatMessage{m}) {
				t.Fatal("accepted unverified input")
			}
		})
	}
}
