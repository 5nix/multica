package service

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/teamquota"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

var ErrLoginBinding = errors.New("login monitor binding changed")

func sameLoginBinding(b teamquota.Binding, row db.TeamRuntimeLogin) bool {
	return row.Generation == b.Generation && row.OwnerID == b.LoginOwnerID && row.Provider == b.Provider && row.ObservedAt.Valid && !row.ObservedAt.Time.Before(b.Since.Truncate(time.Microsecond))
}

// ObserveTeamLogin serializes reports on the runtime. A durable state change
// and its notices commit together. Recovery requires a newer positive report.
func (s *TaskService) ObserveTeamLogin(ctx context.Context, b teamquota.Binding, at time.Time, expired bool) error {
	if s.TxStarter == nil {
		return ErrLoginBinding
	}
	var notices inbox.Deferred
	changed := false
	at = at.Truncate(time.Microsecond)
	err := s.runInTx(ctx, func(q *db.Queries) error {
		rt, err := q.LockAgentRuntimeForAccessChange(ctx, b.RuntimeID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err != nil || !b.ShareSummary || !b.LoginOwnerID.Valid || rt.OwnerID != b.LoginOwnerID || rt.WorkspaceID != b.WorkspaceID || rt.Provider != b.Provider {
			return ErrLoginBinding
		}
		old, err := q.GetTeamRuntimeLogin(ctx, db.GetTeamRuntimeLoginParams{WorkspaceID: b.WorkspaceID, RuntimeID: b.RuntimeID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if old.Generation > b.Generation {
			return ErrLoginBinding
		}
		same := sameLoginBinding(b, old)
		if same && !at.After(old.ObservedAt.Time) {
			return nil
		}
		if old.Generation == b.Generation && !same {
			return ErrLoginBinding
		}
		err = q.SaveTeamRuntimeLogin(ctx, db.SaveTeamRuntimeLoginParams{
			WorkspaceID: b.WorkspaceID, RuntimeID: b.RuntimeID, OwnerID: rt.OwnerID, Provider: b.Provider, Generation: b.Generation,
			ObservedAt: pgtype.Timestamptz{Time: at, Valid: true}, Expired: expired})
		if err != nil {
			return err
		}
		changed = !same || old.Expired != expired
		if !changed || !expired {
			return nil
		}
		admins, err := q.ListTeamLoginAdmins(ctx, b.WorkspaceID)
		if err != nil {
			return err
		}
		for _, user := range admins {
			_, _, err = inbox.Deliver(ctx, q, &notices, inbox.Notification{Params: db.CreateInboxItemParams{
				ID: dbid.NewV7(), WorkspaceID: b.WorkspaceID, RecipientType: "member", RecipientID: user,
				Type: "app_action_result", Severity: "info", ActorType: pgtype.Text{String: "system", Valid: true},
				Title: "A team subscription needs sign-in", Body: pgtype.Text{String: b.Alias, Valid: true}, Details: []byte("{}"),
			}})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	notices.Flush(s.Bus)
	if changed {
		s.RefreshTeamFallback(ctx, []pgtype.UUID{b.RuntimeID})
	}
	return nil
}

// Never infer recovery from missing quota samples or an ordinary heartbeat.
func (s *TaskService) loginExpired(ctx context.Context, q *db.Queries, rt db.AgentRuntime) (bool, error) {
	b, ok := s.TeamQuota.LoginMonitor(rt.WorkspaceID, rt.ID, rt.Provider)
	if !ok || b.LoginOwnerID != rt.OwnerID {
		return false, nil
	}
	row, err := q.GetTeamRuntimeLogin(ctx, db.GetTeamRuntimeLoginParams{WorkspaceID: rt.WorkspaceID, RuntimeID: rt.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return sameLoginBinding(b, row) && row.Expired, nil
}

// Repeat the login check inside the start transaction, including starts
// which do not go through the HTTP preflight. Never move a running claim.
func (s *TaskService) checkFallbackLaunch(ctx context.Context, q *db.Queries, t db.AgentTaskQueue) error {
	if err := s.checkFallbackStart(ctx, q, t); err != nil {
		return err
	}
	if !IsTeamFallbackTask(t) || s.TeamQuota == nil {
		return nil
	}
	rt, err := q.GetAgentRuntime(ctx, t.RuntimeID)
	if err != nil {
		return err
	}
	expired, err := s.loginExpired(ctx, q, rt)
	if err != nil {
		return err
	}
	if expired {
		return errFallbackDenied
	}
	return nil
}
