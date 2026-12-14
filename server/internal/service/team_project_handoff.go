package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// A retry is tied to the original resource, not to whatever repository
// happens to be attached when the next runtime asks for work.
func validateProjectCheckout(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, f db.TeamTaskFallback, expected protocol.ProjectCheckout) error {
	if !expected.Grant() || (t.IssueID.Valid && t.ChatSessionID.Valid) {
		return errFallbackDenied
	}
	if t.AutopilotRunID.Valid && (t.IssueID.Valid || t.ChatSessionID.Valid) {
		return errFallbackDenied
	}
	principals := projectaccess.RunPrincipals(t, f.OwnerID)
	if t.ChatSessionID.Valid {
		principals = append(principals, t.InitiatorUserID)
	}
	project, err := q.GetContinuousHandoffProject(ctx, db.GetContinuousHandoffProjectParams{
		TaskID: t.ID, WorkspaceID: f.WorkspaceID, AgentID: t.AgentID, IssueID: t.IssueID,
		ChatSessionID: t.ChatSessionID, ChatInputTaskID: t.ChatInputTaskID, AutopilotRunID: t.AutopilotRunID, Principals: principals,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return errFallbackDenied
	}
	if err != nil {
		return err
	}
	if t.AutopilotRunID.Valid && !MatchesAutopilotGoal(t, util.UUIDToString(project.AutomationID), project.AutomationTitle.String, project.AutomationDescription.String) {
		return errFallbackDenied
	}
	if expected.ProjectID != util.UUIDToString(project.ID) {
		return errFallbackDenied
	}
	resources, err := q.ListProjectResourcesInWorkspace(ctx, db.ListProjectResourcesInWorkspaceParams{ProjectID: project.ID, WorkspaceID: f.WorkspaceID})
	if err != nil {
		return err
	}
	members := expected.Members()
	if len(resources) != len(members) {
		return errFallbackDenied
	}
	byID := make(map[string]protocol.ProjectCheckout, len(members))
	for _, repo := range members {
		byID[repo.ResourceID] = repo
	}
	for _, resource := range resources {
		repo, ok := byID[util.UUIDToString(resource.ID)]
		if !ok || resource.ResourceType != "github_repo" {
			return errFallbackDenied
		}
		var ref struct {
			URL    string   `json:"url"`
			Ref    string   `json:"ref"`
			Sparse []string `json:"sparse_paths"`
		}
		if json.Unmarshal(resource.ResourceRef, &ref) != nil || ref.URL != repo.URL || ref.Ref != repo.Ref || !util.SparsePathsEqual(ref.Sparse, repo.SparsePaths) {
			return errFallbackDenied
		}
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
		if json.Unmarshal(f.ProjectHandoff, &handoff) != nil || !handoff.Valid() || (len(f.ReleaseProject) > 0 && !handoff.Checkout.Equal(expected)) {
			return errFallbackDenied
		}
		expected = handoff.Checkout
	}
	if len(f.ReleaseProject) == 0 && len(f.ProjectHandoff) == 0 {
		return nil
	}
	return validateProjectCheckout(ctx, q, t, f, expected)
}

const projectWorkerUpgrade = "project_worker_upgrade"

// WaitingForProjectUpgrade distinguishes a queued handoff from a capacity
// wait. Keep the current row claimable so an upgraded daemon can resume it.
func WaitingForProjectUpgrade(t db.AgentTaskQueue, f db.TeamTaskFallback) bool {
	return t.Status == "queued" && !f.Waiting && f.Reason == projectWorkerUpgrade && len(f.ProjectHandoff) > 0
}

// DeferProjectHandoff preserves the exact undelivered generation's edits.
// Advance past this worker if another authorized runtime exists. Otherwise
// leave it queued for a capable poll without waking the same old daemon.
func (s *TaskService) DeferProjectHandoff(ctx context.Context, task db.AgentTaskQueue) error {
	var queued db.AgentTaskQueue
	var notices inbox.Deferred
	err := s.runInTx(ctx, func(q *db.Queries) error {
		a, err := q.GetAgentForClaimUpdate(ctx, task.AgentID)
		if err != nil {
			return err
		}
		queued, err = q.RequeueAgentTaskAfterClaimFailure(ctx, db.RequeueAgentTaskAfterClaimFailureParams{
			TaskID: task.ID, RuntimeID: task.RuntimeID, DispatchedAt: task.DispatchedAt,
		})
		if err != nil {
			return err
		}
		f, targets, err := loadFallback(ctx, q, queued)
		if err != nil {
			return err
		}
		if len(f.ProjectHandoff) == 0 {
			return errFallbackDenied
		}
		if err := s.checkFallbackStart(ctx, q, queued, f); err != nil {
			return err
		}
		cfg, live, err := fallbackConfig(ctx, q, a)
		if err != nil {
			return err
		}
		if cfg.Version < f.Version || !primaryMatches(a, live) || !slices.Contains(live, targets[f.RowIndex].Row) {
			return errFallbackDenied
		}
		for i := range targets {
			if targets[i].RuntimeID == util.UUIDToString(task.RuntimeID) {
				targets[i].Blocked = true
			}
		}
		id, err := s.chooseFallback(ctx, q, a, &f, targets, live, fallbackAdvance)
		if errors.Is(err, errNoFallbackCandidate) {
			if f.Reason == projectWorkerUpgrade {
				return nil
			}
			f.Reason = projectWorkerUpgrade
			queued, err = saveFallbackSelection(ctx, q, queued, f, task.RuntimeID, false)
			if err != nil {
				return err
			}
			return deliverFallbackWait(ctx, q, queued, f.WorkspaceID, &notices)
		}
		if err != nil {
			return err
		}
		queued, err = saveFallbackSelection(ctx, q, queued, f, id, false)
		if err != nil {
			return err
		}
		if f.Waiting {
			return deliverFallbackWait(ctx, q, queued, f.WorkspaceID, &notices)
		}
		return nil
	})
	if err != nil {
		return err
	}
	notices.Flush(s.Bus)
	s.forgetTaskReclaim(queued)
	s.ReconcileAgentStatus(ctx, queued.AgentID)
	s.broadcastTaskEvent(ctx, protocol.EventTaskQueued, queued)
	if queued.RuntimeID != task.RuntimeID {
		s.notifyRuntimeMayHaveWork(queued.RuntimeID, util.UUIDToString(queued.ID))
	}
	return nil
}
