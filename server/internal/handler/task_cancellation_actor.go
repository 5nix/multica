package handler

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
)

// taskCancellationActor snapshots the authenticated actor's display name for
// run history. Identity resolution is best-effort display metadata: the actor
// type and id still persist if the name lookup loses a concurrent race.
func (h *Handler) taskCancellationActor(
	ctx context.Context,
	actorType string,
	actorID string,
) service.TaskCancellationActor {
	actor := service.TaskCancellationActor{Type: actorType}
	id, err := util.ParseUUID(actorID)
	if err != nil {
		return actor
	}
	actor.ID = id
	switch actorType {
	case "member":
		if user, err := h.Queries.GetUser(ctx, id); err == nil {
			actor.Name = user.Name
		}
	case "agent":
		if agent, err := h.Queries.GetAgent(ctx, id); err == nil {
			actor.Name = agent.Name
		}
	}
	return actor
}

// A stop sent to a failed attempt can cancel a different task in its retry
// chain. Attribute the activity to the row that actually changed.
func (h *Handler) recordTaskCancellation(ctx context.Context, workspaceID pgtype.UUID, actorType, actorID string, result *service.CancelTaskResult) {
	if !result.Changed || !result.Task.IssueID.Valid {
		return
	}
	h.recordIssueActivity(ctx, workspaceID, result.Task.IssueID, actorType, actorID, "task_cancelled", map[string]string{
		"task_id":  uuidToString(result.Task.ID),
		"agent_id": uuidToString(result.Task.AgentID),
	})
}
