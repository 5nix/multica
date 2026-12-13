package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/service"
)

// ReportTeamLogin accepts an explicit health observation only from a
// registered monitor. Provider errors and quota samples are not login proof.
func (h *Handler) ReportTeamLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if h.TeamQuota == nil || h.TaskService == nil || !h.FeatureFlags.IsEnabled(ctx, featureflags.TeamFallback, false) {
		http.NotFound(w, r)
		return
	}
	host, ok := h.TeamQuota.Authenticate(r.Header.Get("Authorization"))
	if !ok {
		writeError(w, 401, "collector required")
		return
	}
	var report struct {
		Worker     string    `json:"worker"`
		Generation int64     `json:"generation"`
		Status     string    `json:"status"`
		ObservedAt time.Time `json:"observed_at"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if d.Decode(&report) != nil || d.Decode(new(any)) != io.EOF || (report.Status != "active" && report.Status != "expired") {
		writeError(w, 400, "invalid login observation")
		return
	}
	b, ok := h.TeamQuota.LoginBinding(host, report.Worker, report.Generation)
	now := time.Now()
	if !ok || report.ObservedAt.Before(b.Since) || report.ObservedAt.Before(now.Add(-5*time.Minute)) || report.ObservedAt.After(now) {
		writeError(w, 400, "invalid login observation")
		return
	}
	err := h.TaskService.ObserveTeamLogin(ctx, b, report.ObservedAt, report.Status == "expired")
	if errors.Is(err, service.ErrLoginBinding) {
		writeError(w, 409, "login binding changed")
		return
	}
	if err != nil {
		writeError(w, 500, "login observation unavailable")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
