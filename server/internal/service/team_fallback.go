package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/teamquota"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

var errFallbackDenied = fmt.Errorf("task fallback is no longer authorized: %w", pgx.ErrNoRows)

var errNoFallbackCandidate = fmt.Errorf("no remaining candidate: %w", errFallbackDenied)

type fallbackTarget struct {
	teamfallback.Row
	Blocked      bool   `json:"blocked,omitempty"`
	RuntimeOwner string `json:"runtime_owner"`
	Provider     string `json:"provider"`
}

func (s *TaskService) fallbackEnabled(ctx context.Context) bool {
	return s.FeatureFlags.IsEnabled(ctx, featureflags.TeamFallback, false)
}

func (s *TaskService) routingQuota(ctx context.Context, q *db.Queries, ws pgtype.UUID) (*teamquota.Registry, error) {
	if s.TeamQuota == nil || !s.FeatureFlags.IsEnabled(ctx, featureflags.TeamQuota, false) {
		// Preserve the native protocol's account boundary without consulting
		// persisted collector readings when team quota is turned off.
		return s.TeamQuota, nil
	}
	return TeamQuotaView(ctx, q, s.TeamQuota, ws)
}

// IsTeamFallbackTask identifies tasks that require the additional routing fence.
// Only the marker travels with the queue row. The candidate list stays private.
func IsTeamFallbackTask(t db.AgentTaskQueue) bool {
	var fields map[string]json.RawMessage
	return len(t.Context) > 0 && json.Unmarshal(t.Context, &fields) == nil && fields["team_fallback"] != nil
}

func (s *TaskService) checkFallbackStart(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, f db.TeamTaskFallback) error {
	if !IsTeamFallbackTask(t) {
		return nil
	}
	if !s.fallbackEnabled(ctx) {
		return errFallbackDenied
	}
	if f.InvocationRevoked {
		return errProjectInvocationRevoked
	}
	ok, err := q.TeamTaskFallbackPermitted(ctx, db.TeamTaskFallbackPermittedParams{TaskID: t.ID, AgentID: t.AgentID, RuntimeID: t.RuntimeID})
	if err != nil {
		return err
	}
	if !ok {
		return errFallbackDenied
	}
	if err := checkFallbackSource(ctx, q, t, f.WorkspaceID, f.OwnerID); err != nil {
		return err
	}
	return checkProjectHandoff(ctx, q, t, f)
}

// CheckRepositorySource reuses the live project and invocation checks for a
// running task. A later checkout must not rely solely on the original claim.
func (s *TaskService) CheckRepositorySource(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, workspace pgtype.UUID) error {
	a, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: t.AgentID, WorkspaceID: workspace})
	if err != nil || a.ArchivedAt.Valid {
		return errFallbackDenied
	}
	if err := s.CheckEntryProjectAccess(ctx, q, t); err != nil {
		return err
	}
	return checkFallbackSource(ctx, q, t, workspace, a.OwnerID)
}

func checkFallbackSource(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, workspace, owner pgtype.UUID) error {
	var projects []pgtype.UUID
	if t.ChatSessionID.Valid {
		// A user can attach a project after sending the message. Repeat the
		// check at assembly, token issuance and start without reversing locks.
		session, err := q.GetChatSession(ctx, t.ChatSessionID)
		if err != nil {
			return err
		}
		if session.WorkspaceID != workspace || !eligibleFallbackChat(t, session) {
			return errFallbackDenied
		}
		if session.ProjectID.Valid {
			projects = append(projects, session.ProjectID)
		}
	} else if t.AutopilotRunID.Valid {
		run, err := q.GetAutopilotRun(ctx, t.AutopilotRunID)
		if err != nil {
			return err
		}
		ap, err := q.GetAutopilot(ctx, run.AutopilotID)
		if err != nil {
			return err
		}
		var input struct {
			ProjectID *string `json:"autopilot_project_id"`
		}
		if json.Unmarshal(t.Context, &input) != nil || input.ProjectID == nil || *input.ProjectID != util.UUIDToString(ap.ProjectID) {
			return errFallbackDenied
		}
		if ap.WorkspaceID != workspace || ap.AssigneeType != "agent" || ap.AssigneeID != t.AgentID ||
			ap.ExecutionMode != "run_only" || (run.TaskID.Valid && run.TaskID != t.ID) {
			return errFallbackDenied
		}
		if t.RetryOfTaskID.Valid && (run.Status != "running" || run.TaskID != t.ID || !MatchesAutopilotGoal(t, util.UUIDToString(ap.ID), ap.Title, ap.Description.String)) {
			return errFallbackDenied
		}
		if ap.ProjectID.Valid {
			projects = append(projects, ap.ProjectID)
		}
	} else {
		var err error
		projects, err = projectaccess.TaskProjects(ctx, q, t)
		if err != nil {
			return err
		}
	}
	if len(projects) > 0 {
		// Project membership and permission to invoke a shared agent can
		// change independently while a task is waiting for its runtime.
		if IsTeamFallbackTask(t) && t.OriginatorUserID.Valid && t.OriginatorUserID != owner {
			agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: t.AgentID, WorkspaceID: workspace})
			if err != nil {
				return err
			}
			if agent.OwnerID != owner || agent.ArchivedAt.Valid {
				return errFallbackDenied
			}
			allowed, err := memberMayInvokeAgent(ctx, q, agent, t.OriginatorUserID, workspace)
			if err != nil {
				return err
			}
			if !allowed {
				return errProjectInvocationRevoked
			}
		}
		hidden, err := projectaccess.ForPrincipals(ctx, q, workspace, projectaccess.RunPrincipals(t, owner)...)
		if err != nil {
			return err
		}
		if !hidden.CanSeeProjects(projects) || slices.Contains(projects, projectaccess.Unresolved) {
			return errFallbackDenied
		}
	}
	if t.DocID.Valid {
		return checkFallbackDoc(ctx, q, t)
	}
	return nil
}

func checkFallbackDoc(ctx context.Context, q *db.Queries, t db.AgentTaskQueue) error {
	dc, ok := ParseDocCommentContext(t)
	if !ok || !t.OriginatorUserID.Valid || t.DelegatedFromTaskID.Valid || len(t.RuntimeMcpOverlay) != 0 || len(t.RuntimeConnectedApps) != 0 {
		return errFallbackDenied
	}
	ws, err := util.ParseUUID(dc.WorkspaceID)
	if err != nil {
		return errFallbackDenied
	}
	allowed, err := q.TeamFallbackDocPermitted(ctx, db.TeamFallbackDocPermittedParams{
		WorkspaceID: ws, DocID: t.DocID, AgentID: t.AgentID, ThreadID: t.DocThreadID,
		CommentID: t.DocCommentID, UserID: t.OriginatorUserID,
	})
	if err != nil {
		return err
	}
	if !allowed {
		return errFallbackDenied
	}
	return nil
}

func loadFallback(ctx context.Context, q *db.Queries, t db.AgentTaskQueue) (db.TeamTaskFallback, []fallbackTarget, error) {
	f, err := q.GetTeamTaskFallback(ctx, db.GetTeamTaskFallbackParams{TaskID: t.ID, AgentID: t.AgentID})
	if err != nil {
		return f, nil, err
	}
	var targets []fallbackTarget
	if json.Unmarshal(f.Candidates, &targets) != nil || f.RowIndex < 0 || int(f.RowIndex) >= len(targets) || targets[f.RowIndex].RuntimeID != util.UUIDToString(t.RuntimeID) {
		return f, nil, errFallbackDenied
	}
	return f, targets, nil
}

// ResolveTeamFallback projects one authorized selection onto a delivery-local
// copy. It never rebinds the agent or changes another request's selection.
func (s *TaskService) ResolveTeamFallback(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, a db.Agent) (db.Agent, error) {
	if !IsTeamFallbackTask(t) || a.ID != t.AgentID {
		return db.Agent{}, errFallbackDenied
	}
	f, targets, err := loadFallback(ctx, q, t)
	if err != nil {
		return db.Agent{}, err
	}
	if err := s.checkFallbackStart(ctx, q, t, f); err != nil {
		return db.Agent{}, err
	}
	if f.OwnerID != a.OwnerID || f.WorkspaceID != a.WorkspaceID || f.Waiting {
		return db.Agent{}, errFallbackDenied
	}
	row := targets[f.RowIndex]
	if a.RuntimeID != t.RuntimeID {
		a.ServiceTier = pgtype.Text{}
	}
	a.RuntimeID = t.RuntimeID
	a.Model = pgtype.Text{String: row.Model, Valid: row.Model != ""}
	a.ThinkingLevel = pgtype.Text{String: row.ThinkingLevel, Valid: row.ThinkingLevel != ""}
	return a, nil
}

// CanQueueOffline allows a waitable primary to enter ordered scheduling.
// Permission or provider failures must still be rejected at admission.
func (s *TaskService) CanQueueOffline(ctx context.Context, a db.Agent, verdict AgentVerdict) bool {
	return verdict.Availability == AgentWaitable && s.UsesTeamFallback(ctx, a)
}

// UsesTeamFallback reports whether new work for this agent will enter the
// ordered scheduler. A stale primary binding keeps native dispatch semantics.
func (s *TaskService) UsesTeamFallback(ctx context.Context, a db.Agent) bool {
	if s == nil || !s.fallbackEnabled(ctx) {
		return false
	}
	_, rows, err := fallbackConfig(ctx, s.Queries, a)
	return err == nil && len(rows) > 1 && primaryMatches(a, rows)
}

func fallbackConfig(ctx context.Context, q *db.Queries, a db.Agent) (db.TeamAgentFallback, []teamfallback.Row, error) {
	cfg, err := q.GetTeamFallbackConfig(ctx, db.GetTeamFallbackConfigParams{WorkspaceID: a.WorkspaceID, AgentID: a.ID})
	if err != nil {
		return cfg, nil, err
	}
	var rows []teamfallback.Row
	if json.Unmarshal(cfg.Rows, &rows) != nil || len(rows) == 0 {
		return cfg, nil, errFallbackDenied
	}
	return cfg, rows, nil
}

func primaryMatches(a db.Agent, rows []teamfallback.Row) bool {
	return len(rows) > 0 && rows[0] == (teamfallback.Row{RuntimeID: util.UUIDToString(a.RuntimeID), Model: a.Model.String, ThinkingLevel: a.ThinkingLevel.String})
}

type fallbackSelection int

const (
	fallbackInitial fallbackSelection = iota
	fallbackRefresh
	fallbackAdvance
)

func fallbackQuotaHolds(raw []byte) (map[int][]teamquota.QuotaHold, error) {
	var holds map[int][]teamquota.QuotaHold
	if len(raw) > 0 && !bytes.Equal(raw, []byte("{}")) {
		if json.Unmarshal(raw, &holds) != nil || holds == nil {
			return nil, errFallbackDenied
		}
	}
	return holds, nil
}

// Choose only before dispatch. Native claim locks serialize capacity, so a
// busy runtime keeps its place. An unavailable row can only move forward.
func (s *TaskService) chooseFallback(ctx context.Context, q *db.Queries, a db.Agent, f *db.TeamTaskFallback, targets []fallbackTarget, live []teamfallback.Row, mode fallbackSelection) (pgtype.UUID, error) {
	if a.ArchivedAt.Valid || !a.OwnerID.Valid || a.OwnerID != f.OwnerID || a.WorkspaceID != f.WorkspaceID {
		return pgtype.UUID{}, errFallbackDenied
	}
	member, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: a.OwnerID, WorkspaceID: a.WorkspaceID})
	if err != nil {
		return pgtype.UUID{}, err
	}
	if member.Role != "owner" && member.Role != "admin" && member.Role != "member" {
		return pgtype.UUID{}, errFallbackDenied
	}
	now := time.Now()
	start := int(f.RowIndex)
	holds, err := fallbackQuotaHolds(f.QuotaWait)
	if err != nil {
		return pgtype.UUID{}, err
	}
	dirty := false
	// Revocation must retire a pending slot even if probe storage is unavailable.
	var view *teamquota.Registry
	var quotaLoaded bool
	firstAuthorized, chosen := -1, -1
	for i := start; i < len(targets); i++ {
		target := &targets[i]
		if target.Blocked {
			continue
		}
		id, err := util.ParseUUID(target.RuntimeID)
		if err != nil {
			return pgtype.UUID{}, errFallbackDenied
		}
		rt, err := q.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: id, WorkspaceID: a.WorkspaceID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return pgtype.UUID{}, err
		}
		if mode == fallbackInitial && err == nil {
			target.Provider = rt.Provider
			target.RuntimeOwner = util.UUIDToString(rt.OwnerID)
		}
		if err != nil || !RuntimeAllowsUser(rt, a.OwnerID) || !slices.Contains(live, target.Row) || target.Provider != rt.Provider || target.RuntimeOwner != util.UUIDToString(rt.OwnerID) {
			if mode == fallbackInitial && i > start {
				target.Blocked = true
				continue
			}
			// Only an advance has already revalidated its selected row.
			// Its starting index is an unselected candidate, not the owner.
			if i == start && mode != fallbackAdvance {
				return pgtype.UUID{}, errFallbackDenied
			}
			continue
		}
		if firstAuthorized < 0 {
			firstAuthorized = i
		}
		if chosen >= 0 || rt.Status != "online" {
			continue
		}
		expired, err := s.loginExpired(ctx, q, rt)
		if err != nil {
			return pgtype.UUID{}, err
		}
		if expired {
			continue
		}
		if !quotaLoaded {
			view, err = s.routingQuota(ctx, q, a.WorkspaceID)
			if err != nil {
				return pgtype.UUID{}, err
			}
			quotaLoaded = true
		}
		sample, err := q.GetRuntimeRateLimit(ctx, id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return pgtype.UUID{}, err
		}
		if sample.WorkspaceID != a.WorkspaceID {
			sample = db.RuntimeRateLimit{}
		}
		pending := view.PendingQuota(a.WorkspaceID, id, rt.Provider, target.Model, sample.Snapshot, sample.UpdatedAt.Time, now, holds[i])
		if !slices.Equal(holds[i], pending) {
			dirty = true
			if len(pending) == 0 {
				delete(holds, i)
			} else {
				if holds == nil {
					holds = make(map[int][]teamquota.QuotaHold)
				}
				holds[i] = pending
			}
		}
		if len(pending) > 0 {
			continue
		}
		chosen = i
		if mode != fallbackInitial {
			break
		}
	}
	if firstAuthorized < 0 {
		return pgtype.UUID{}, errNoFallbackCandidate
	}
	f.Waiting = chosen < 0
	if f.Waiting {
		chosen = firstAuthorized
	}
	if chosen > start {
		if f.Reason == projectWorkerUpgrade {
			f.Reason = "initial"
		}
		f.RowIndex = int32(chosen)
		f.Retries = 0
	}
	// The cursor never moves back. Discard evidence for rows left behind.
	for index := range holds {
		if index < int(f.RowIndex) {
			delete(holds, index)
			dirty = true
		}
	}
	if dirty {
		f.QuotaWait, err = json.Marshal(holds)
		if err != nil {
			return pgtype.UUID{}, err
		}
	}
	return util.ParseUUID(targets[f.RowIndex].RuntimeID)
}

func saveFallbackSelection(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, f db.TeamTaskFallback, id pgtype.UUID, insert bool) (db.AgentTaskQueue, error) {
	if insert {
		// A successor inherits the route but never its parent's delivery grant.
		if err := q.InsertTeamTaskFallback(ctx, db.InsertTeamTaskFallbackParams{
			TaskID: t.ID, WorkspaceID: f.WorkspaceID, AgentID: f.AgentID, OwnerID: f.OwnerID,
			RootTaskID: f.RootTaskID, Version: f.Version, Candidates: f.Candidates, ProjectHandoff: f.ProjectHandoff,
			RowIndex: f.RowIndex, Retries: f.Retries, Waiting: f.Waiting, Reason: f.Reason,
		}); err != nil {
			return t, err
		}
	}
	// A new chat row starts on the agent default, which need not be the
	// runtime that completed the previous turn. Check that history at claim.
	fresh := t.RetryOfTaskID.Valid || (!t.ChatSessionID.Valid && (t.RuntimeID != id || f.RowIndex > 0))
	return q.SetTeamTaskFallback(ctx, db.SetTeamTaskFallbackParams{TaskID: t.ID, WorkspaceID: f.WorkspaceID, AgentID: t.AgentID, RuntimeID: id, RowIndex: f.RowIndex, Waiting: f.Waiting, Retries: f.Retries, Reason: f.Reason, QuotaWait: f.QuotaWait, Fresh: fresh})
}

func (s *TaskService) routeNewIssue(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, notices *inbox.Deferred) (db.AgentTaskQueue, error) {
	if !t.IssueID.Valid || t.ChatSessionID.Valid || t.AutopilotRunID.Valid || t.RuleVersionID.Valid || t.SquadID.Valid || t.ChannelContextRevision.Valid || t.Status != "queued" {
		return t, nil
	}
	a, err := q.GetAgent(ctx, t.AgentID)
	if err != nil {
		return t, err
	}
	return s.routeNewFallback(ctx, q, t, a, notices)
}

// A queued turn cannot gain or switch project access through a session edit.
func eligibleFallbackChat(t db.AgentTaskQueue, session db.ChatSession) bool {
	var input struct {
		ProjectID string `json:"chat_project_id"`
	}
	if len(t.Context) != 0 && json.Unmarshal(t.Context, &input) != nil {
		return false
	}
	return input.ProjectID == util.UUIDToString(session.ProjectID) && t.InitiatorUserID.Valid && t.InitiatorUserID == session.CreatorID && session.AgentID == t.AgentID &&
		session.Status == "active" && !session.IsAgentIntro &&
		t.ChatSessionID == session.ID && t.ChatInputTaskID.Valid && !t.ChannelContextRevision.Valid &&
		len(t.RuntimeMcpOverlay) == 0 && len(t.RuntimeConnectedApps) == 0
}

func (s *TaskService) routeDirectChat(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, a db.Agent, session db.ChatSession, notices *inbox.Deferred) (db.AgentTaskQueue, error) {
	if !s.fallbackEnabled(ctx) || session.WorkspaceID != a.WorkspaceID || !eligibleFallbackChat(t, session) || t.ChatInputTaskID != t.ID {
		return t, nil
	}
	return s.routeNewFallback(ctx, q, t, a, notices)
}

func (s *TaskService) routeNewFallback(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, a db.Agent, notices *inbox.Deferred) (db.AgentTaskQueue, error) {
	cfg, rows, err := fallbackConfig(ctx, q, a)
	if err == pgx.ErrNoRows {
		return t, nil
	}
	if err != nil || len(rows) < 2 {
		return t, err
	}
	// A native merge may have replaced the primary outside the editor.
	// Admit only the new native binding until the ordered list is repaired.
	if !primaryMatches(a, rows) {
		return t, nil
	}
	targets := make([]fallbackTarget, len(rows))
	for i, row := range rows {
		targets[i].Row = row
	}
	f := db.TeamTaskFallback{TaskID: t.ID, RootTaskID: t.ID, WorkspaceID: a.WorkspaceID, AgentID: a.ID, OwnerID: a.OwnerID, Version: cfg.Version, Reason: "initial"}
	id, err := s.chooseFallback(ctx, q, a, &f, targets, rows, fallbackInitial)
	if err != nil {
		return t, err
	}
	f.Candidates, err = json.Marshal(targets)
	if err != nil {
		return t, err
	}
	t, err = saveFallbackSelection(ctx, q, t, f, id, true)
	if err == nil && f.Waiting {
		err = deliverFallbackWait(ctx, q, t, f.WorkspaceID, notices)
	}
	return t, err
}

// Only an unchanged wait can be shared, and only for this scan. A wait
// cannot authorize dispatch. Every wake-up or invalidation takes its own locks.
type unchangedFallbackWait struct {
	runtime pgtype.UUID
	route   db.TeamTaskFallback
}

func (w *unchangedFallbackWait) matches(p db.ListTeamFallbackPendingRow) bool {
	if w == nil || !p.Waiting || p.RuntimeID != w.runtime {
		return false
	}
	f := &w.route
	return p.WorkspaceID == f.WorkspaceID && p.AgentID == f.AgentID && p.OwnerID == f.OwnerID &&
		p.Version == f.Version && p.RowIndex == f.RowIndex &&
		bytes.Equal(p.WaitCandidates, f.Candidates) && bytes.Equal(p.WaitQuota, f.QuotaWait)
}

// RefreshTeamFallback rechecks unstarted routes on runtime changes and claims.
// Concurrent signals serialize on the agent and re-read the persisted wait.
func (s *TaskService) RefreshTeamFallback(ctx context.Context, ids []pgtype.UUID) {
	if len(ids) == 0 || !s.fallbackEnabled(ctx) {
		return
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = util.UUIDToString(id)
	}
	pending, err := s.Queries.ListTeamFallbackPending(ctx, db.ListTeamFallbackPendingParams{RuntimeIds: ids, RuntimeKeys: keys})
	if err != nil {
		slog.Warn("could not refresh queued runtime choices", "error", err)
		return
	}
	var invalid []pgtype.UUID
	views := make(map[pgtype.UUID]*teamquota.Registry)
	unchanged := make(map[pgtype.UUID]*unchangedFallbackWait)
	for _, p := range pending {
		if ctx.Err() != nil {
			return
		}
		if p.InvocationRevoked {
			invalid = append(invalid, p.TaskID)
			continue
		}
		if unchanged[p.AgentID].matches(p) {
			continue
		}
		delete(unchanged, p.AgentID)
		if p.Permitted && !p.LoginExpired {
			view, loaded := views[p.WorkspaceID]
			if !loaded {
				view, err = s.routingQuota(ctx, s.Queries, p.WorkspaceID)
				if err != nil {
					slog.Warn("could not read team quota for refresh", "error", err)
					continue
				}
				views[p.WorkspaceID] = view
			}
			if !view.Exhausted(p.WorkspaceID, p.RuntimeID, p.Provider, p.Model, p.Snapshot, p.UpdatedAt.Time, time.Now()) {
				continue
			}
		}
		var notices inbox.Deferred
		var changed db.AgentTaskQueue
		var stable *unchangedFallbackWait
		err = s.runInTx(ctx, func(q *db.Queries) error {
			a, err := q.GetAgentForClaimUpdate(ctx, p.AgentID)
			if err != nil {
				return err
			}
			t, err := q.LockTeamFallbackPending(ctx, db.LockTeamFallbackPendingParams{ID: p.TaskID, AgentID: p.AgentID})
			if err != nil {
				return err
			}
			f, targets, err := loadFallback(ctx, q, t)
			if err != nil {
				return err
			}
			cfg, live, err := fallbackConfig(ctx, q, a)
			if err != nil {
				return err
			}
			if cfg.Version < f.Version || !primaryMatches(a, live) {
				return errFallbackDenied
			}
			before := f.RowIndex
			waiting := f.Waiting
			previousHolds := f.QuotaWait
			id, err := s.chooseFallback(ctx, q, a, &f, targets, live, fallbackRefresh)
			if err != nil {
				return err
			}
			if f.RowIndex == before && f.Waiting == waiting && bytes.Equal(f.QuotaWait, previousHolds) {
				if f.Waiting {
					stable = &unchangedFallbackWait{runtime: t.RuntimeID, route: f}
				}
				return nil
			}
			updated, err := saveFallbackSelection(ctx, q, t, f, id, false)
			if err != nil {
				return err
			}
			if !f.Waiting {
				changed = updated
			} else if !waiting && f.Reason != projectWorkerUpgrade {
				return deliverFallbackWait(ctx, q, updated, f.WorkspaceID, &notices)
			}
			return nil
		})
		if errors.Is(err, pgx.ErrNoRows) {
			// A skipped lock may also look absent. The cleanup rechecks live
			// permissions and queue state under its own conditional update.
			invalid = append(invalid, p.TaskID)
			continue
		}
		if err != nil {
			slog.Warn("could not refresh task runtime choice", "task_id", util.UUIDToString(p.TaskID), "error", err)
			continue
		}
		if stable != nil {
			unchanged[p.AgentID] = stable
		}
		notices.Flush(s.Bus)
		if changed.ID.Valid {
			s.notifyRuntimeMayHaveWork(changed.RuntimeID, util.UUIDToString(changed.ID))
		}
	}
	s.RetireInvalidTeamFallback(ctx, invalid)
}

// RetireInvalidTeamFallback settles pending work outside the agent update
// transaction. The committed revocation still blocks start and retry if a
// queue row is busy. The next refresh or sweep repeats the conditional write.
func (s *TaskService) RetireInvalidTeamFallback(ctx context.Context, invalid []pgtype.UUID) {
	if len(invalid) > 0 {
		failed, err := s.terminateTasksInTx(ctx, func(q *db.Queries) ([]db.AgentTaskQueue, error) {
			return q.FailInvalidTeamFallback(ctx, db.FailInvalidTeamFallbackParams{Enabled: true, TaskIds: invalid, MaxPerTick: int32(len(invalid))})
		})
		if err != nil {
			slog.Warn("could not retire revoked runtime choices", "error", err)
			return
		}
		s.HandleFailedTasks(ctx, failed)
	}
}

// Plan a successor inside the terminal transition. A sweep, a generic access
// error, or an older daemon's incomplete report cannot certify a safe rerun.
type fallbackRetry struct {
	route   db.TeamTaskFallback
	runtime pgtype.UUID
	fireAt  pgtype.Timestamptz
}

// CanReleaseFallbackRerun keeps a manual rerun tied to its source unless
// the user explicitly chose a new checkout. ForceFreshSession alone is set
// even on reruns that resume the previous workdir.
func CanReleaseFallbackRerun(t db.AgentTaskQueue, projectCheckout bool) bool {
	return !t.RerunOfTaskID.Valid || (projectCheckout && t.ForceFreshSession && IsFreshRerun(t))
}

func (s *TaskService) planFallbackRetry(ctx context.Context, q *db.Queries, t db.AgentTaskQueue, report protocol.TaskFailRequest, rejection *claimRejection) (*fallbackRetry, error) {
	prelaunch := rejection != nil
	direct := !t.IssueID.Valid && t.ChatSessionID.Valid && t.ChatInputTaskID.Valid && !t.ChannelContextRevision.Valid
	automation := t.AutopilotRunID.Valid && !t.IssueID.Valid && !t.ChatSessionID.Valid
	discussion := prelaunch && t.DocID.Valid && !t.IssueID.Valid && !t.ChatSessionID.Valid
	// A quick-create command may already have filed an issue once started.
	// Only a server-fenced, unstarted project dispatch can move to another row.
	var quickWorkspace string
	if prelaunch && !t.StartedAt.Valid && !t.DocID.Valid && !t.SquadID.Valid && !t.UsageSquadID.Valid {
		if qc, ok := parseQuickCreateContext(t); ok && qc.ProjectID != "" && qc.SquadID == "" && qc.SourceContextID == "" &&
			t.OriginatorUserID.Valid && qc.RequesterID == util.UUIDToString(t.OriginatorUserID) {
			quickWorkspace = qc.WorkspaceID
		}
	}
	quick := quickWorkspace != ""
	if !s.fallbackEnabled(ctx) || (!t.IssueID.Valid && !direct && !discussion && !automation && !quick) || IsTriageTask(t) || t.MaxAttempts <= 1 || t.Attempt >= 32 || (t.AutopilotRunID.Valid && !automation) || t.BranchName.String != "" || t.DurableWorkDir.String != "" {
		return nil, nil
	}
	if automation && prelaunch {
		// Only a current, project-bound run can transfer its dispatch.
		var input struct {
			ProjectID string `json:"autopilot_project_id"`
		}
		if json.Unmarshal(t.Context, &input) != nil || input.ProjectID == "" {
			return nil, nil
		}
	}
	if t.TriggerEvidenceKind.String == "issue_wakeup" {
		// A recorded check-in has already published the result of this
		// scheduled check, even if the provider reported no tool calls.
		if HasWakeupCheckin(t) {
			return nil, nil
		}
		if err := checkWakeupDispatch(ctx, q, t); err != nil {
			return nil, err
		}
	}
	if discussion {
		if err := checkFallbackDoc(ctx, q, t); err != nil {
			return nil, err
		}
	}
	if !prelaunch && (!t.StartedAt.Valid || !releasedForClaim(t, report.ExecutionRelease) || !report.NoToolCallsStarted || report.FailureReason == "" || report.FailureReason != t.FailureReason.String) {
		return nil, nil
	}
	f, targets, err := loadFallback(ctx, q, t)
	if err != nil {
		return nil, err
	}
	if f.InvocationRevoked || (quick && quickWorkspace != util.UUIDToString(f.WorkspaceID)) {
		return nil, errFallbackDenied
	}
	// An offline runtime can mask a simultaneous access change at start.
	// Check the source before carrying any unstarted dispatch forward.
	if prelaunch && !discussion {
		if err := checkFallbackSource(ctx, q, t, f.WorkspaceID, f.OwnerID); err != nil {
			return nil, err
		}
		if err := checkProjectHandoff(ctx, q, t, f); err != nil {
			return nil, err
		}
	}
	code := t.FailureReason.String
	// Only the server can settle a monitored login failure before launch.
	if code == "login_expired" && !prelaunch {
		return nil, nil
	}
	action := teamfallback.AfterFailure(teamfallback.Failure{Code: code, Retries: int(f.Retries), Stopped: true, WriterReleased: true})
	if action != "retry" && action != "advance" {
		return nil, nil
	}
	a, err := q.GetAgent(ctx, t.AgentID)
	if err != nil {
		return nil, err
	}
	cfg, live, err := fallbackConfig(ctx, q, a)
	if err != nil {
		return nil, err
	}
	if cfg.Version < f.Version || !primaryMatches(a, live) || f.Waiting || !slices.Contains(live, targets[f.RowIndex].Row) {
		return nil, errFallbackDenied
	}
	rt, err := q.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: t.RuntimeID, WorkspaceID: a.WorkspaceID})
	if err != nil {
		return nil, err
	}
	if !RuntimeAllowsUser(rt, a.OwnerID) || targets[f.RowIndex].RuntimeOwner != util.UUIDToString(rt.OwnerID) || targets[f.RowIndex].Provider != rt.Provider {
		return nil, errFallbackDenied
	}
	// A scratch directory belongs to this attempt only. Preserve the actual
	// path on the failed row. SetTeamTaskFallback forces a fresh successor.
	if prelaunch && t.WorkDir.String != "" {
		return nil, nil
	}
	if !prelaunch {
		if f.ReleaseRuntimeID != t.RuntimeID || !f.ReleaseDispatchedAt.Valid ||
			!f.ReleaseDispatchedAt.Time.Equal(t.DispatchedAt.Time) || report.WorkDir == "" ||
			report.ExecutionRelease.ScratchTaskID != util.UUIDToString(t.ID) ||
			rt.ProfileID.Valid || !taskfailure.SupportsExecutionRelease(rt.Provider, code, report.Error) || !CanReleaseFallbackRerun(t, len(f.ReleaseProject) > 0) ||
			(t.ChatSessionID.Valid && !direct) || t.DocID.Valid || t.SquadID.Valid || (t.RuleVersionID.Valid && !automation) ||
			t.ChannelContextRevision.Valid || report.RetiredSessionID != "" || report.SessionRolloutMissing {
			return nil, nil
		}
		if rt.Provider == "claude" {
			// A negotiated steering channel is harmless until it accepts input.
			// Never replay a turn that may have consumed extra instructions.
			extra, err := q.HasTeamExecutionSupplement(ctx, db.HasTeamExecutionSupplementParams{WorkspaceID: f.WorkspaceID, TaskID: t.ID})
			if err != nil || extra {
				return nil, err
			}
		}
		// Direct chats and run-only automations can continue only with their original project grant.
		// Scratch retries are reserved for issues without a project.
		requiresCheckout := direct || automation
		if t.IssueID.Valid {
			issue, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: t.IssueID, WorkspaceID: f.WorkspaceID})
			if err != nil {
				return nil, err
			}
			requiresCheckout = issue.ProjectID.Valid
		}
		handoff := report.ExecutionRelease.ProjectHandoff
		if requiresCheckout || len(f.ReleaseProject) > 0 || handoff != nil || len(f.ProjectHandoff) > 0 {
			var grant protocol.ProjectCheckout
			if !handoff.Valid() || report.ExecutionRelease.ProjectEditDigest != handoff.Digest() || json.Unmarshal(f.ReleaseProject, &grant) != nil || !grant.Accepts(handoff.Checkout) {
				return nil, nil
			}
			if err := checkFallbackSource(ctx, q, t, f.WorkspaceID, f.OwnerID); err != nil {
				return nil, err
			}
			if err := validateProjectCheckout(ctx, q, t, f, grant); err != nil {
				return nil, err
			}
			// Claude can only pass on the work it received. It cannot publish edits.
			if rt.Provider == "claude" {
				original := protocol.ProjectHandoff{Checkout: handoff.Checkout}
				if len(f.ProjectHandoff) > 0 && json.Unmarshal(f.ProjectHandoff, &original) != nil {
					return nil, nil
				}
				if original.Digest() != handoff.Digest() {
					return nil, nil
				}
			}
			f.ProjectHandoff, err = json.Marshal(handoff)
			if err != nil || len(f.ProjectHandoff) > 480<<10 {
				return nil, nil
			}
		}
	}
	if (code == "offline" || code == string(taskfailure.ReasonRuntimeOffline)) && rt.Status != "offline" {
		return nil, nil
	}
	if code == "login_expired" {
		expired, err := s.loginExpired(ctx, q, rt)
		if err != nil || !expired {
			return nil, err
		}
	}
	previous := f.RowIndex
	mode := fallbackRefresh
	if action == "advance" {
		mode = fallbackAdvance
		f.RowIndex++
		if code == string(taskfailure.ReasonAgentProviderQuotaLimit) || code == "provider_quota_limit" {
			// A model-specific limit can leave the next model on this
			// runtime available. Reuse the observed holds even if the
			// runtime's snapshot has disappeared since the start check.
			if prelaunch {
				if len(rejection.quotaWait) == 0 {
					return nil, nil
				}
				f.QuotaWait = rejection.quotaWait
			} else {
				// An explicit subscription denial precedes the next quota poll.
				// Hold every alias of this runtime until a newer reading arrives.
				holds, err := fallbackQuotaHolds(f.QuotaWait)
				if err != nil {
					return nil, err
				}
				if holds == nil {
					holds = make(map[int][]teamquota.QuotaHold)
				}
				kind := "session"
				if strings.Contains(strings.ToLower(report.Error), "weekly limit") {
					kind = "weekly"
				}
				hold := teamquota.QuotaHold{Kind: kind, ObservedAt: time.Now()}
				for i := int(previous); i < len(targets); i++ {
					if targets[i].RuntimeID == targets[previous].RuntimeID {
						holds[i] = append(holds[i], hold)
					}
				}
				f.QuotaWait, err = json.Marshal(holds)
				if err != nil {
					return nil, err
				}
			}
		}
		for int(f.RowIndex) < len(targets) && targets[f.RowIndex].Blocked {
			f.RowIndex++
		}
		if int(f.RowIndex) >= len(targets) {
			// A confirmed quota denial can wait on the last row just like
			// a prelaunch outage. Never revive a spent transient retry budget.
			if code != string(taskfailure.ReasonAgentProviderQuotaLimit) && (!prelaunch || (code != "login_expired" && code != string(taskfailure.ReasonRuntimeOffline))) {
				return nil, nil
			}
			f.RowIndex = previous
			f.Reason = code
			id, err := s.chooseFallback(ctx, q, a, &f, targets, live, fallbackRefresh)
			if err != nil || !f.Waiting {
				return nil, err
			}
			return &fallbackRetry{route: f, runtime: id}, nil
		}
		f.Retries = 0
	} else {
		f.Retries++
	}
	f.Reason = code
	id, err := s.chooseFallback(ctx, q, a, &f, targets, live, mode)
	if err != nil {
		return nil, err
	}
	plan := &fallbackRetry{route: f, runtime: id}
	if f.RowIndex == previous {
		delay := time.Second << (f.Retries - 1)
		plan.fireAt = pgtype.Timestamptz{Time: time.Now().Add(delay), Valid: true}
	}
	return plan, nil
}

// A failure identifies its dispatch independently of whether it can be retried.
// Older outbox records may carry a generation only inside the release.
func lockFailureReport(ctx context.Context, q *db.Queries, id pgtype.UUID, report *protocol.TaskFailRequest) error {
	runtime, stamp := report.RuntimeID, report.DispatchedAt
	release := report.ExecutionRelease
	if runtime == "" && stamp == "" {
		if release == nil {
			return nil
		}
		runtime, stamp = release.RuntimeID, release.DispatchedAt
	}
	current, err := lockTerminalDispatch(ctx, q, id, runtime, stamp)
	if err != nil {
		return err
	}
	if release != nil {
		releasedAt, err := time.Parse(time.RFC3339Nano, release.DispatchedAt)
		if err != nil || !releasedAt.Equal(current.DispatchedAt.Time) || release.RuntimeID != runtime || current.Status != "running" {
			return ErrClaimGenerationSuperseded
		}
	}
	// Preserve the path already pinned by the execution. A contradictory
	// terminal path can record failure but cannot authorize another attempt.
	if release != nil && current.WorkDir.String != "" && current.WorkDir.String != report.WorkDir {
		report.WorkDir = current.WorkDir.String
		report.ExecutionRelease = nil
	}
	return nil
}

func releasedForClaim(t db.AgentTaskQueue, release *protocol.TaskExecutionRelease) bool {
	if release == nil || !release.ProcessStopped || !release.WriterReleased || !t.DispatchedAt.Valid || release.RuntimeID != util.UUIDToString(t.RuntimeID) {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, release.DispatchedAt)
	return err == nil && at.Equal(t.DispatchedAt.Time)
}

// ErrFallbackUnavailable rolls back an unstarted claim. The HTTP caller can
// then settle the exact dispatch without holding the start transaction open.
var ErrFallbackUnavailable = fmt.Errorf("selected runtime unavailable: %w", pgx.ErrNoRows)

// Like an unavailable runtime, a revoked invocation must be checked again
// after the start transaction rolls back. It must never select another row.
var errProjectInvocationRevoked = fmt.Errorf("project agent invocation revoked: %w", ErrFallbackUnavailable)

// Read the rule and the creator's current authority in the same transaction
// as the start or retry. A claim can outlive a rule edit or disable.
func checkWakeupDispatch(ctx context.Context, q *db.Queries, task db.AgentTaskQueue) error {
	wakeups := IssueWakeupService{Tasks: &TaskService{Queries: q}}
	err := wakeups.CheckClaim(ctx, task)
	if errors.Is(err, ErrWakeupForbidden) {
		return errFallbackDenied
	}
	return err
}

// CheckEntryProjectAccess revalidates quick-create and wakeup principals
// even on agents with no ordered runtime configuration.
func (s *TaskService) CheckEntryProjectAccess(ctx context.Context, q *db.Queries, t db.AgentTaskQueue) error {
	if t.ChatSessionID.Valid && !IsTeamFallbackTask(t) {
		var grant struct {
			Revoked bool `json:"chat_invocation_revoked"`
		}
		if json.Unmarshal(t.Context, &grant) == nil && grant.Revoked {
			return errFallbackDenied
		}
		return nil
	}
	if t.TriggerEvidenceKind.String == "issue_wakeup" {
		if err := checkWakeupDispatch(ctx, q, t); err != nil {
			return err
		}
	} else {
		qc, ok := parseQuickCreateContext(t)
		if !ok || (qc.ProjectID == "" && qc.ParentIssueID == "" && len(qc.AttachmentIDs) == 0) {
			return nil
		}
	}
	a, err := q.GetAgent(ctx, t.AgentID)
	if err != nil {
		return err
	}
	return checkFallbackSource(ctx, q, t, a.WorkspaceID, a.OwnerID)
}

func (s *TaskService) checkFallbackLaunch(ctx context.Context, q *db.Queries, t db.AgentTaskQueue) error {
	if err := s.CheckEntryProjectAccess(ctx, q, t); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFallbackUnavailable
		}
		return err
	}
	if !IsTeamFallbackTask(t) {
		return nil
	}
	reason, _, err := s.fallbackLaunchBlock(ctx, q, t)
	if err != nil {
		return err
	}
	if reason != "" {
		return ErrFallbackUnavailable
	}
	return nil
}

// Read the selected model and quota inside the claim transaction. Native
// readings apply even when there is no configured collector. A replay of an
// already running claim never goes through this gate.
func (s *TaskService) fallbackLaunchBlock(ctx context.Context, q *db.Queries, t db.AgentTaskQueue) (taskfailure.Reason, []byte, error) {
	if !s.fallbackEnabled(ctx) {
		return "", nil, errFallbackDenied
	}
	f, targets, err := loadFallback(ctx, q, t)
	if err != nil {
		return "", nil, err
	}
	if f.InvocationRevoked {
		return "", nil, errProjectInvocationRevoked
	}
	rt, err := q.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: t.RuntimeID, WorkspaceID: f.WorkspaceID})
	if err != nil {
		return "", nil, err
	}
	if rt.Status == "offline" {
		return taskfailure.ReasonRuntimeOffline, nil, nil
	}
	if err := s.checkFallbackStart(ctx, q, t, f); err != nil {
		return "", nil, err
	}
	expired, err := s.loginExpired(ctx, q, rt)
	if err != nil {
		return "", nil, err
	}
	if expired {
		return "login_expired", nil, nil
	}
	sample, err := q.GetRuntimeRateLimit(ctx, rt.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", nil, err
	}
	if sample.WorkspaceID != f.WorkspaceID {
		sample = db.RuntimeRateLimit{}
	}
	view, err := s.routingQuota(ctx, q, f.WorkspaceID)
	if err != nil {
		return "", nil, err
	}
	now := time.Now()
	pending := func(i int, prior []teamquota.QuotaHold) []teamquota.QuotaHold {
		return view.PendingQuota(f.WorkspaceID, rt.ID, rt.Provider, targets[i].Model, sample.Snapshot, sample.UpdatedAt.Time, now, prior)
	}
	start := int(f.RowIndex)
	current := pending(start, nil)
	if len(current) == 0 {
		return "", nil, nil
	}
	// Freeze all affected rows from this single observation. A weekly
	// account limit applies to every model, while a family or group limit
	// applies only to matching rows. Keep existing holds on other runtimes.
	holds, err := fallbackQuotaHolds(f.QuotaWait)
	if err != nil {
		return "", nil, err
	}
	if holds == nil {
		holds = make(map[int][]teamquota.QuotaHold)
	}
	holds[start] = current
	for i := start + 1; i < len(targets); i++ {
		if targets[i].Blocked || targets[i].RuntimeID != targets[start].RuntimeID {
			continue
		}
		if active := pending(i, holds[i]); len(active) > 0 {
			holds[i] = active
		} else {
			delete(holds, i)
		}
	}
	wait, err := json.Marshal(holds)
	return taskfailure.ReasonAgentProviderQuotaLimit, wait, err
}

// SettleUnavailableFallback closes only an unstarted claim. A failed compare
// against its generation never authorizes a successor.
func (s *TaskService) SettleUnavailableFallback(ctx context.Context, t db.AgentTaskQueue) (bool, error) {
	if t.Status != "dispatched" {
		return false, nil
	}
	if err := s.CheckEntryProjectAccess(ctx, s.Queries, t); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		detail := "Project access changed before launch."
		if t.TriggerEvidenceKind.String == "issue_wakeup" {
			detail = "Wakeup or project access changed before launch."
		}
		_, err = s.FailClaimedTask(ctx, t, detail, taskfailure.ReasonInvalidTaskIdentity.String())
		return err == nil, err
	}
	if !IsTeamFallbackTask(t) || !s.fallbackEnabled(ctx) {
		return false, nil
	}
	reason, quotaWait, err := s.fallbackLaunchBlock(ctx, s.Queries, t)
	if errors.Is(err, errProjectInvocationRevoked) {
		_, err = s.FailClaimedTask(ctx, t, "Agent access changed before launch.", taskfailure.ReasonInvalidTaskIdentity.String())
		return err == nil, err
	}
	if err != nil || reason == "" {
		return false, err
	}
	_, _, err = s.failTaskWithTransition(ctx, t.ID, protocol.TaskFailRequest{
		Error: "Selected runtime became unavailable before launch.", FailureReason: reason.String(),
	}, &claimRejection{generation: claimGenerationOf(t), quotaWait: quotaWait})
	return err == nil, err
}
