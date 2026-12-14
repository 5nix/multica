package handler

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestChatAttachmentCannotBecomeIssueInput(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	f := newFallbackChat(t, false)
	ctx := t.Context()
	issue := parseUUID(dbfx.Issue(t, "Separate scope"))
	ws := parseUUID(testWorkspaceID)
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	q := testHandler.Queries.WithTx(tx)
	id := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	ids := []pgtype.UUID{id}
	_, err = q.CreateAttachment(ctx, db.CreateAttachmentParams{ID: id, WorkspaceID: ws, ChatSessionID: parseUUID(f.session), UploaderType: "member", UploaderID: f.member.UserID, Filename: "chat.txt", Url: "/chat.txt", ContentType: "text/plain", SizeBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	locked, err := q.LockAttachmentsForIssueLink(ctx, db.LockAttachmentsForIssueLinkParams{WorkspaceID: ws, AttachmentIds: ids})
	if err != nil || len(locked) != 0 {
		t.Errorf("accepted chat file for issue lock: %d %v", len(locked), err)
	}
	linked, err := q.LinkAttachmentsToIssue(ctx, db.LinkAttachmentsToIssueParams{IssueID: issue, WorkspaceID: ws, AttachmentIds: ids, BumpRevision: true})
	if err != nil || linked.LinkedCount != 0 || linked.IssueRevision != 0 {
		t.Errorf("adopted chat file: %+v %v", linked, err)
	}
	// A mixed historical record must never reach another task via an issue snapshot.
	if _, err := tx.Exec(ctx, "UPDATE attachment SET issue_id=$1 WHERE id=$2", issue, id); err != nil {
		t.Fatal(err)
	}
	listed, err := q.ListAttachmentsByIssue(ctx, db.ListAttachmentsByIssueParams{IssueID: issue, WorkspaceID: ws})
	if err != nil || len(listed) != 0 {
		t.Errorf("issue exposed chat file: %d %v", len(listed), err)
	}
	copied, err := q.ListSourceContextIssueAttachments(ctx, db.ListSourceContextIssueAttachmentsParams{IssueID: issue, WorkspaceID: ws})
	if err != nil || len(copied) != 0 {
		t.Errorf("source inherited chat file: %d %v", len(copied), err)
	}
}
