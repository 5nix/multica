package service

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type interactiveChatKey struct{}
type interactiveChat struct{ user, session pgtype.UUID }

// WithInteractiveChat identifies a member's authenticated send at the chat
// endpoint. An approval continuation also sends as a member, but does not
// originate there. Never persist session credentials or accept this from JSON.
func WithInteractiveChat(ctx context.Context, user, session pgtype.UUID) context.Context {
	return context.WithValue(ctx, interactiveChatKey{}, interactiveChat{user, session})
}

func directChatContext(ctx context.Context, session db.ChatSession, initiator, uploader, task pgtype.UUID, actor string) []byte {
	fields := map[string]string{"chat_input_actor_type": actor}
	if session.ProjectID.Valid {
		fields["chat_project_id"] = util.UUIDToString(session.ProjectID)
	}
	live, ok := ctx.Value(interactiveChatKey{}).(interactiveChat)
	if ok && actor == "member" && initiator.Valid && initiator == session.CreatorID && initiator == uploader &&
		live.user == initiator && live.session == session.ID && session.ID.Valid && task.Valid {
		// A copied context on a later task does not carry the original authority.
		fields["interactive_chat_task"] = util.UUIDToString(task)
	}
	b, _ := json.Marshal(fields)
	return b
}
