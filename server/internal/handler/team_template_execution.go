package handler

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ReviewedTemplate is the complete projection available to the trusted
// controller. It contains no agent credentials, directories or session data.
type ReviewedTemplate struct {
	Instance, Owner, Source string
	Version                 int64
	Instructions            string
	Candidate               teamfallback.Row
}

func templateInstance(workspace, user, source string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("personal-template-v1\x00"+workspace+"\x00"+user+"\x00"+source)))
}

// OpenReviewedPersonalRun keeps the native source task and its concurrency slot.
// It never grants the author access to the requester's resources.
func (h *Handler) OpenReviewedPersonalRun(ctx context.Context, c teammanaged.Claim, p *teammanaged.Permit, version int64) (*PersonalRun, error) {
	if version <= 0 {
		return nil, teamfiles.ErrDenied
	}
	return h.openPersonalRun(ctx, c, p, version)
}

func (r *PersonalRun) ReviewedTemplate(ctx context.Context) (ReviewedTemplate, error) {
	if r == nil || r.reviewVersion <= 0 {
		return ReviewedTemplate{}, teamfiles.ErrDenied
	}
	a, err := r.validate(ctx)
	if err != nil {
		return ReviewedTemplate{}, err
	}
	return ReviewedTemplate{Instance: templateInstance(r.claim.Workspace, r.user, r.agent), Owner: r.user, Source: r.agent,
		Version: r.reviewVersion, Instructions: a.Instructions, Candidate: fallbackPrimary(a)}, nil
}

// Rebuild the projection from one committed snapshot. A new
// decision only applies to subsequently enqueued work, even if identical.
func (r *PersonalRun) reviewMatches(ctx context.Context, t db.AgentTaskQueue, selected db.Agent) bool {
	h := r.h
	if !h.FeatureFlags.IsEnabled(ctx, featureflags.TeamTemplates, false) || !t.CreatedAt.Valid {
		return false
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return false
	}
	defer tx.Rollback(ctx)
	// A concurrent heartbeat holds a row lock without changing authority.
	// Use a fresh snapshot on every check, including after resource I/O.
	if _, err = tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
		return false
	}
	q := h.Queries.WithTx(tx)
	source, err := q.GetAgent(ctx, t.AgentID)
	if err != nil || source.WorkspaceID != selected.WorkspaceID || source.OwnerID != selected.OwnerID || source.Instructions != selected.Instructions {
		return false
	}
	review, err := q.GetTeamTemplateReview(ctx, db.GetTeamTemplateReviewParams{WorkspaceID: source.WorkspaceID, AgentID: source.ID})
	if err != nil || review.Version != r.reviewVersion || !review.ReviewedAt.Valid || !review.ReviewedAt.Time.Before(t.CreatedAt.Time) ||
		review.Fingerprint == "" || !templateReviewer(ctx, q, review) {
		return false
	}
	caller, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: source.WorkspaceID, UserID: t.InitiatorUserID})
	if err != nil || !roleAllowed(caller.Role, "member", "owner", "admin") {
		return false
	}
	preview, err := h.templatePreview(ctx, tx, source, review.ReviewedBy, false)
	if err != nil || !preview.Eligible || preview.Fingerprint != review.Fingerprint {
		return false
	}
	for _, candidate := range preview.Rows {
		if candidate.Row == fallbackPrimary(selected) {
			return true
		}
	}
	return false
}
