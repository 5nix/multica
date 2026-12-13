package service

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/attribution"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Call only on entry to waiting, in the transaction that owns the queue row.
// A muted or inaccessible notice is final for this wait, even after a restart.
func deliverFallbackWait(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, workspace pgtype.UUID, notices *inbox.Deferred) error {
	recipient := t.OriginatorUserID
	if !recipient.Valid || t.OriginatorSource.String != attribution.SourceDirectHuman.String() || t.DelegatedFromTaskID.Valid {
		return nil
	}
	a, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: t.AgentID, WorkspaceID: workspace})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	allowed, err := memberMayInvokeAgent(ctx, q, a, recipient, workspace)
	if err != nil || !allowed {
		return err
	}
	switch {
	case t.ChatSessionID.Valid:
		session, err := q.GetChatSession(ctx, t.ChatSessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if session.WorkspaceID != workspace || recipient != t.InitiatorUserID || !eligibleFallbackChat(t, session) {
			return nil
		}
	case t.DocID.Valid:
		if err := checkFallbackDoc(ctx, q, t); err != nil {
			if errors.Is(err, errFallbackDenied) {
				return nil
			}
			return err
		}
	case t.IssueID.Valid:
		if _, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: t.IssueID, WorkspaceID: workspace}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		hidden, err := projectaccess.ForPrincipals(ctx, q, workspace, recipient)
		if err != nil {
			return err
		}
		projects, err := projectaccess.TaskProjects(ctx, q, t)
		if err != nil || !hidden.CanSeeProjects(projects) {
			return err
		}
	default:
		return nil
	}
	// Keep the notice standalone. Linking the issue would let inbox readers
	// enrich it with the issue title and project metadata.
	details, err := json.Marshal(map[string]string{"task_id": util.UUIDToString(t.ID)})
	if err != nil {
		return err
	}
	_, _, err = inbox.Deliver(ctx, q, notices, inbox.Notification{Params: db.CreateInboxItemParams{
		ID: dbid.NewV7(), WorkspaceID: workspace, RecipientType: "member", RecipientID: recipient,
		Type: "app_action_result", Severity: "info", ActorType: pgtype.Text{String: "system", Valid: true},
		Title:   "Task waiting for an available runtime",
		Body:    pgtype.Text{String: "The task will resume automatically when a runtime becomes available.", Valid: true},
		Details: details,
	}})
	return err
}
