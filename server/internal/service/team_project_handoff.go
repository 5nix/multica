package service

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// A retry is tied to the original resource, not to whatever repository
// happens to be attached when the next runtime asks for work.
func validateProjectCheckout(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, workspace pgtype.UUID, expected protocol.ProjectCheckout) error {
	if !expected.Pinned() || !t.IssueID.Valid {
		return errFallbackDenied
	}
	issue, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: t.IssueID, WorkspaceID: workspace})
	if err != nil {
		return err
	}
	if expected.ProjectID != util.UUIDToString(issue.ProjectID) {
		return errFallbackDenied
	}
	resources, err := q.ListProjectResourcesInWorkspace(ctx, db.ListProjectResourcesInWorkspaceParams{ProjectID: issue.ProjectID, WorkspaceID: workspace})
	if err != nil {
		return err
	}
	if len(resources) != 1 || resources[0].ResourceType != "github_repo" || expected.ResourceID != util.UUIDToString(resources[0].ID) {
		return errFallbackDenied
	}
	var ref struct {
		URL    string   `json:"url"`
		Ref    string   `json:"ref"`
		Sparse []string `json:"sparse_paths"`
	}
	if json.Unmarshal(resources[0].ResourceRef, &ref) != nil || ref.URL != expected.URL || ref.Ref != expected.Ref || len(ref.Sparse) != 0 {
		return errFallbackDenied
	}
	return nil
}

func checkProjectHandoff(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, f db.TeamTaskFallback) error {
	var expected protocol.ProjectCheckout
	if len(f.ReleaseProject) > 0 && json.Unmarshal(f.ReleaseProject, &expected) != nil {
		return errFallbackDenied
	}
	if len(f.ProjectHandoff) > 0 {
		var handoff protocol.ProjectHandoff
		if json.Unmarshal(f.ProjectHandoff, &handoff) != nil || !handoff.Valid() || (len(f.ReleaseProject) > 0 && handoff.Checkout != expected) {
			return errFallbackDenied
		}
		expected = handoff.Checkout
	}
	if len(f.ReleaseProject) == 0 && len(f.ProjectHandoff) == 0 {
		return nil
	}
	return validateProjectCheckout(ctx, q, t, f.WorkspaceID, expected)
}
