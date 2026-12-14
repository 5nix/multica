package service

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/attribution"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Call only on entry to waiting, in the transaction that owns the queue row.
// A muted or inaccessible notice is final for this wait, even after a restart.
func deliverFallbackWait(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, workspace pgtype.UUID, notices *inbox.Deferred) error {
	recipient := t.OriginatorUserID
	// Scheduled and webhook runs retain the member who armed the trigger.
	// Never substitute a rule publisher or agent owner from audit attribution.
	source := attribution.Source(t.OriginatorSource.String)
	if !recipient.Valid || t.DelegatedFromTaskID.Valid ||
		(source != attribution.SourceDirectHuman && source != attribution.SourceTriggerOwner) {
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
	if t.ChatSessionID.Valid && recipient != t.InitiatorUserID {
		return nil
	}
	if !t.ChatSessionID.Valid && !t.IssueID.Valid && !t.DocID.Valid && !t.AutopilotRunID.Valid {
		// Quick create has no issue until the agent files one. Only the
		// original requester in this workspace can receive its wait notice.
		qc, ok := parseQuickCreateContext(t)
		if !ok || source != attribution.SourceDirectHuman || qc.RequesterID != util.UUIDToString(recipient) || qc.WorkspaceID != util.UUIDToString(workspace) {
			return nil
		}
	}
	if err := checkFallbackSource(ctx, q, t, workspace, a.OwnerID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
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
