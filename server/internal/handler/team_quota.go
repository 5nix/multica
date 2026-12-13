package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/teamquota"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func (h *Handler) teamQuotaMember(w http.ResponseWriter, r *http.Request, admin bool) (db.Member, bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !h.FeatureFlags.IsEnabled(r.Context(), featureflags.TeamQuota, false) {
		http.NotFound(w, r)
		return db.Member{}, false
	}
	if r.Header.Get("X-Actor-Source") != "" || middleware.IsPersonalAccessToken(r.Context()) {
		writeError(w, http.StatusForbidden, "user session required")
		return db.Member{}, false
	}
	member, ok := h.requireWorkspaceMember(w, r, h.resolveWorkspaceID(r), "workspace not found")
	if !ok {
		return db.Member{}, false
	}
	if !isWorkspaceAdmin(member) && (admin || member.Role != "member") {
		writeError(w, http.StatusForbidden, "insufficient workspace permissions")
		return db.Member{}, false
	}
	return member, true
}

type quotaSubscription struct {
	Alias    string             `json:"alias"`
	Provider string             `json:"provider"`
	Windows  []teamquota.Window `json:"windows"`
}

func (h *Handler) GetTeamQuota(w http.ResponseWriter, r *http.Request) {
	member, ok := h.teamQuotaMember(w, r, false)
	if !ok {
		return
	}
	now := time.Now()
	subscriptions := make([]quotaSubscription, 0)
	view, err := service.TeamQuotaView(r.Context(), h.Queries, h.TeamQuota, member.WorkspaceID)
	if err != nil {
		writeError(w, 500, "failed to load quota")
		return
	}
	for _, binding := range view.Snapshot(member.WorkspaceID) {
		rt, err := h.Queries.GetAgentRuntimeForWorkspace(r.Context(), db.GetAgentRuntimeForWorkspaceParams{ID: binding.RuntimeID, WorkspaceID: member.WorkspaceID})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			writeError(w, 500, "failed to load subscription")
			return
		}
		if rt.Provider != binding.Provider || !rt.OwnerID.Valid || rt.OwnerID != binding.SnapshotOwner {
			continue
		}
		// A team probe can publish its own summary independently of machine access.
		// Never use the machine's native report without the owner's current consent.
		samples := binding.Samples
		if h.canUseRuntimeForAgent(r, member, rt) {
			row, err := h.Queries.GetRuntimeRateLimit(r.Context(), rt.ID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				writeError(w, 500, "failed to load quota")
				return
			}
			var snap runtimeRateLimitSnapshot
			if err == nil && row.WorkspaceID == member.WorkspaceID && json.Unmarshal(row.Snapshot, &snap) == nil && !snap.ObservedAt.Before(binding.Since) && !row.UpdatedAt.Time.Before(binding.Since) {
				samples = appendNativeWindows(samples, snap, row.UpdatedAt.Time, now)
			}
		} else if !binding.ShareSummary {
			continue
		}
		subscriptions = append(subscriptions, quotaSubscription{Alias: binding.Alias, Provider: binding.Provider, Windows: teamquota.Aggregate(samples, now)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscriptions": subscriptions, "can_view_usage": isWorkspaceAdmin(member)})
}

func (h *Handler) ReportTeamQuota(w http.ResponseWriter, r *http.Request) {
	if !h.FeatureFlags.IsEnabled(r.Context(), featureflags.TeamQuota, false) || h.TeamQuota == nil {
		http.NotFound(w, r)
		return
	}
	host, ok := h.TeamQuota.Authenticate(r.Header.Get("Authorization"))
	if !ok {
		writeError(w, 401, "invalid collector")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	decoder.DisallowUnknownFields()
	var batch struct {
		Samples []teamquota.Report `json:"samples"`
	}
	if decoder.Decode(&batch) != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, 400, "invalid quota batch")
		return
	}
	prepared, ok := h.TeamQuota.Prepare(host, batch.Samples, time.Now())
	if !ok {
		writeError(w, 400, "invalid quota batch")
		return
	}
	if h.TxStarter == nil {
		writeError(w, 503, "quota storage unavailable")
		return
	}
	ctx := r.Context()
	err := pgx.BeginFunc(ctx, h.TxStarter, func(tx pgx.Tx) error {
		return service.SaveTeamQuota(ctx, h.Queries.WithTx(tx), prepared)
	})
	if errors.Is(err, service.ErrQuotaBinding) {
		writeError(w, 400, "invalid quota batch")
		return
	}
	if err != nil {
		writeError(w, 500, "could not save quota")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// The native protocol accepts overage up to 1000 percent and a small clock
// skew. Cap those at the read boundary without modifying the stored snapshot.
func appendNativeWindows(samples []teamquota.Sample, snap runtimeRateLimitSnapshot, received, now time.Time) []teamquota.Sample {
	if received.After(now) {
		received = now
	}
	if snap.ObservedAt.After(received) {
		snap.ObservedAt = received
	}
	for _, window := range snap.Windows {
		if window.UsedPercent != nil && *window.UsedPercent > 100 {
			limit := 100.0
			window.UsedPercent = &limit
		}
		// A rejection without a window name cannot be assigned to every group.
		if len(snap.Windows) == 1 && snap.Status == "rejected" && window.Status == "" {
			window.Status = "rejected"
		}
		samples = append(samples, teamquota.Sample{
			Source: "native", Kind: window.Kind, UsedPercent: window.UsedPercent,
			ObservedAt: snap.ObservedAt, ResetsAt: window.ResetsAt, Status: window.Status,
		})
	}
	return samples
}
