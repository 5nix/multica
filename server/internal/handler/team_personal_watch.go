package handler

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A random stamp records continuity only. Current permissions are checked
// independently. A restored role or runtime never restores an old stamp.
type personalAuthority struct {
	workspace         pgtype.UUID
	resources, stamps []pgtype.UUID
}

func (a *personalAuthority) watch(ctx context.Context, q *db.Queries, kind string, resource, subject pgtype.UUID) error {
	if !a.workspace.Valid || !resource.Valid || !subject.Valid {
		return teamfiles.ErrDenied
	}
	stamp, err := q.WatchPersonalAuthority(ctx, db.WatchPersonalAuthorityParams{
		WorkspaceID: a.workspace, ResourceID: resource, Kind: kind, SubjectID: subject,
	})
	if err != nil || !stamp.Valid {
		return teamfiles.ErrDenied
	}
	a.resources = append(a.resources, resource)
	a.stamps = append(a.stamps, stamp)
	return nil
}

func (a personalAuthority) current(ctx context.Context, q *db.Queries) bool {
	if !a.workspace.Valid || len(a.stamps) == 0 {
		return false
	}
	ok, err := q.PersonalAuthorityCurrent(ctx, db.PersonalAuthorityCurrentParams{
		WorkspaceID: a.workspace, Resources: a.resources, Stamps: a.stamps,
	})
	return err == nil && ok
}

func (r *PersonalRun) watchAuthority(ctx context.Context, t db.AgentTaskQueue) error {
	ws, err := util.ParseUUID(r.claim.Workspace)
	if err != nil {
		return teamfiles.ErrDenied
	}
	r.authority.workspace = ws
	for _, key := range []struct {
		kind string
		id   pgtype.UUID
	}{
		{"member", t.InitiatorUserID}, {"agent", t.AgentID}, {"chat_session", t.ChatSessionID}, {"agent_runtime", t.RuntimeID},
	} {
		if err := r.authority.watch(ctx, r.h.Queries, key.kind, key.id, key.id); err != nil {
			return err
		}
	}
	return nil
}

// The project watch belongs to this selection. Losing it should not prevent
// the user from granting a different file to the same run.
func (r *PersonalRun) watchProject(ctx context.Context, scope teamfiles.Scope) (personalAuthority, error) {
	var a personalAuthority
	if scope.Kind != teamfiles.Project {
		return a, nil
	}
	project, err := util.ParseUUID(scope.ProjectID)
	if err != nil {
		return a, teamfiles.ErrDenied
	}
	user, err := util.ParseUUID(r.user)
	if err != nil {
		return a, teamfiles.ErrDenied
	}
	a.workspace = r.authority.workspace
	err = a.watch(ctx, r.h.Queries, "project", project, user)
	return a, err
}

func (f runFile) current(ctx context.Context, q *db.Queries) bool {
	return !f.project.workspace.Valid || f.project.current(ctx, q)
}
