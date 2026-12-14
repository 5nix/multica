package projectaccess

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// TaskQuerier is the subset of *db.Queries TaskProjects reads.
type TaskQuerier interface {
	ListQuickCreateAttachmentProjects(ctx context.Context, arg db.ListQuickCreateAttachmentProjectsParams) ([]db.ListQuickCreateAttachmentProjectsRow, error)
	ListIssueProjectIDs(ctx context.Context, ids []pgtype.UUID) ([]db.ListIssueProjectIDsRow, error)
	ListAutopilotRunProjectIDs(ctx context.Context, ids []pgtype.UUID) ([]db.ListAutopilotRunProjectIDsRow, error)
}

// quickCreateContext mirrors the project references in service.QuickCreateContext.
type quickCreateContext struct {
	Type                 string   `json:"type"`
	ProjectID            string   `json:"project_id"`
	ParentIssueID        string   `json:"parent_issue_id"`
	WorkspaceID          string   `json:"workspace_id"`
	AttachmentIDs        []string `json:"attachment_ids"`
	AttachmentProjectIDs []string `json:"attachment_project_ids"`
}

// TaskProjects returns the projects whose content a run reads. A viewer must
// see every project to read or stop the run. Chat routes check the creator.
func TaskProjects(ctx context.Context, q TaskQuerier, task db.AgentTaskQueue) ([]pgtype.UUID, error) {
	projects, err := TasksProjects(ctx, q, []db.AgentTaskQueue{task})
	if err != nil {
		return nil, err
	}
	return projects[0], nil
}

// TasksProjects batches issue and autopilot lookups, plus one attachment
// lookup per workspace with quick creates. Results follow the input order.
// A run whose own issue no longer exists gets Unresolved: deleting an issue
// deletes its runs, so such a run comes from a replica that has not caught up,
// and the project it was in is unknown.
func TasksProjects(ctx context.Context, q TaskQuerier, tasks []db.AgentTaskQueue) ([][]pgtype.UUID, error) {
	projects := make([][]pgtype.UUID, len(tasks))
	issues := make([]pgtype.UUID, len(tasks))
	runs := make([]pgtype.UUID, len(tasks))
	inputs := make(attachmentUses)
	issueSet := map[pgtype.UUID]struct{}{}
	runSet := map[pgtype.UUID]struct{}{}
	for i, task := range tasks {
		var qc quickCreateContext
		quick := bytes.Contains(task.Context, []byte(`"quick_create"`)) &&
			json.Unmarshal(task.Context, &qc) == nil && qc.Type == "quick_create"
		if quick {
			inputs.collect(i, qc, projects)
		}
		switch {
		case task.IssueID.Valid:
			issues[i] = task.IssueID
		case task.ChatSessionID.Valid:
			continue
		case task.AutopilotRunID.Valid:
			runs[i] = task.AutopilotRunID
			runSet[task.AutopilotRunID] = struct{}{}
		default:
			if !quick {
				continue
			}
			if id, err := util.ParseUUID(qc.ProjectID); err == nil {
				projects[i] = append(projects[i], id)
			}
			if id, err := util.ParseUUID(qc.ParentIssueID); err == nil {
				issues[i] = id
			}
		}
		if issues[i].Valid {
			issueSet[issues[i]] = struct{}{}
		}
	}
	if err := inputs.resolve(ctx, q, projects); err != nil {
		return nil, err
	}
	issueProjects := map[pgtype.UUID]pgtype.UUID{}
	if len(issueSet) > 0 {
		ids := make([]pgtype.UUID, 0, len(issueSet))
		for id := range issueSet {
			ids = append(ids, id)
		}
		rows, err := q.ListIssueProjectIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			issueProjects[row.ID] = row.ProjectID
		}
	}
	runProjects := map[pgtype.UUID]pgtype.UUID{}
	if len(runSet) > 0 {
		ids := make([]pgtype.UUID, 0, len(runSet))
		for id := range runSet {
			ids = append(ids, id)
		}
		rows, err := q.ListAutopilotRunProjectIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			runProjects[row.ID] = row.ProjectID
		}
	}
	for i, task := range tasks {
		if projectID, found := issueProjects[issues[i]]; projectID.Valid {
			projects[i] = append(projects[i], projectID)
		} else if !found && task.IssueID.Valid {
			projects[i] = append(projects[i], Unresolved)
		}
		if projectID := runProjects[runs[i]]; projectID.Valid {
			projects[i] = append(projects[i], projectID)
		}
	}
	return projects, nil
}

// CanSeeProjects reports whether every listed project is visible.
func (h Hidden) CanSeeProjects(projectIDs []pgtype.UUID) bool {
	for _, id := range projectIDs {
		if !h.CanSeeProject(id) {
			return false
		}
	}
	return true
}

// AttachmentProjects keeps an unbound upload (a null project) distinct
// from a missing or ineligible attachment (no entry).
func AttachmentProjects(ctx context.Context, q TaskQuerier, workspace pgtype.UUID, ids []pgtype.UUID) (map[pgtype.UUID]pgtype.UUID, error) {
	rows, err := q.ListQuickCreateAttachmentProjects(ctx, db.ListQuickCreateAttachmentProjectsParams{WorkspaceID: workspace, Ids: ids})
	if err != nil {
		return nil, err
	}
	out := make(map[pgtype.UUID]pgtype.UUID, len(rows))
	for _, row := range rows {
		out[row.ID] = row.ProjectID
	}
	return out, nil
}

type attachmentUse struct {
	index int
	id    pgtype.UUID
}
type attachmentUses map[pgtype.UUID][]attachmentUse

// An issue can move between projects. Retain the original input scope
// as well as the current one, even if the task has since created an issue.
func (inputs attachmentUses) collect(i int, qc quickCreateContext, projects [][]pgtype.UUID) {
	if len(qc.AttachmentIDs) == 0 {
		return
	}
	for _, raw := range qc.AttachmentProjectIDs {
		id, err := util.ParseUUID(raw)
		if err != nil {
			id = Unresolved
		}
		projects[i] = append(projects[i], id)
	}
	ws, err := util.ParseUUID(qc.WorkspaceID)
	if err != nil {
		projects[i] = append(projects[i], Unresolved)
		return
	}
	for _, raw := range qc.AttachmentIDs {
		id, err := util.ParseUUID(raw)
		if err != nil {
			projects[i] = append(projects[i], Unresolved)
			continue
		}
		inputs[ws] = append(inputs[ws], attachmentUse{i, id})
	}
}

func (inputs attachmentUses) resolve(ctx context.Context, q TaskQuerier, projects [][]pgtype.UUID) error {
	for ws, uses := range inputs {
		ids := make([]pgtype.UUID, len(uses))
		for i, use := range uses {
			ids[i] = use.id
		}
		scope, err := AttachmentProjects(ctx, q, ws, ids)
		if err != nil {
			return err
		}
		for _, use := range uses {
			project, ok := scope[use.id]
			if !ok {
				project = Unresolved
			}
			if project.Valid {
				projects[use.index] = append(projects[use.index], project)
			}
		}
	}
	return nil
}
