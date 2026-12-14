package teamquota

import (
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestRoutingConflictingBindingFence(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ws := pgtype.UUID{Valid: true, Bytes: [16]byte{1}}
	rt := pgtype.UUID{Valid: true, Bytes: [16]byte{2}}
	other := pgtype.UUID{Valid: true, Bytes: [16]byte{3}}
	b := Binding{WorkspaceID: ws, RuntimeID: rt, Provider: "codex", Since: now.Add(-time.Minute), ShareSummary: true}
	view := NewView(nil, b)
	if len(view.Snapshot(ws)) != 0 {
		t.Fatal("conflicting binding exposed")
	}
	rejected := []byte(`{"observed_at":"2026-01-01T00:00:00Z","windows":[{"kind":"session","status":"rejected"}]}`)
	positive := []byte(`{"observed_at":"2026-01-01T00:00:00Z","windows":[{"kind":"session","used_percent":10}]}`)
	prior := []QuotaHold{{Kind: "session", ObservedAt: now.Add(-2 * time.Minute)}}
	if view.Exhausted(ws, rt, "codex", "", rejected, now, now) {
		t.Error("unattributed rejection exhausted a new request")
	}
	if got := view.PendingQuota(ws, rt, "codex", "", positive, now, now, prior); !slices.Equal(got, prior) {
		t.Errorf("unattributed recovery changed holds: %+v", got)
	}
	if !view.Exhausted(ws, other, "codex", "", rejected, now, now) || !view.Exhausted(other, rt, "codex", "", rejected, now, now) {
		t.Error("conflict affected an unrelated runtime or workspace")
	}
}
