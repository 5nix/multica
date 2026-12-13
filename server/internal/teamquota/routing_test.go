package teamquota

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestRoutingNative(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var r *Registry
	for _, tc := range []struct {
		name, model, fields string
		want                bool
	}{
		{"generic", "", `"windows":[{"kind":"weekly","used_percent":100}]`, true},
		{"overage", "sonnet", `"windows":[{"kind":"session","used_percent":1000}]`, true},
		{"invalid overage", "", `"windows":[{"kind":"session","used_percent":1001}]`, false},
		{"single", "claude-opus-4-6", `"status":"rejected","windows":[{"kind":"weekly_opus"}]`, true},
		{"ambiguous rejection", "", `"status":"rejected","windows":[{"kind":"weekly"},{"kind":"session"}]`, false},
		{"other family", "sonnet", `"windows":[{"kind":"weekly_opus","status":"rejected"}]`, false},
		{"ambiguous family", "opusplan", `"windows":[{"kind":"weekly_opus","status":"rejected"}]`, false},
		{"sonnet", "Claude-3-5-Sonnet-20241022", `"windows":[{"kind":"weekly_sonnet","status":"rejected"}]`, true},
		{"missing model", "", `"windows":[{"kind":"weekly_sonnet","status":"rejected"}]`, false},
		{"unknown", "", `"windows":[{"kind":"weekly","status":"unknown","used_percent":100}]`, false},
		{"prediction", "", `"windows":[{"kind":"weekly","source":"prediction","used_percent":100}]`, false},
		{"reset", "", `"windows":[{"kind":"weekly","used_percent":100,"resets_at":"2026-01-01T00:00:00Z"}]`, false},
		{"invalid", "", `"windows":{`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"observed_at":"2026-01-01T00:01:00Z",` + tc.fields + `}`)
			check := func(received, at time.Time) bool {
				return r.Exhausted(pgtype.UUID{}, pgtype.UUID{}, "claude", tc.model, raw, received, at)
			}
			if check(now, now) != tc.want || check(now, now.Add(MaxAge)) || check(now.Add(-MaxAge), now) {
				t.Fatal("unexpected decision at observation or expiry")
			}
		})
	}
}

func TestRoutingBinding(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ws := pgtype.UUID{Valid: true, Bytes: [16]byte{1}}
	rt := pgtype.UUID{Valid: true, Bytes: [16]byte{2}}
	since := now.Add(-time.Minute)
	registry := func(shared bool, group string, extra ...string) *Registry {
		t.Helper()
		b := Binding{WorkspaceID: ws, RuntimeID: rt, Provider: "agy", Alias: "Synthetic", Worker: "worker", Generation: 2, Since: since, ShareSummary: shared, Groups: append([]string{"Pro", "Flash"}, extra...)}
		raw, err := json.Marshal([]any{map[string]any{"token_sha256": strings.Repeat("0", 64), "bindings": []Binding{b}}})
		if err != nil {
			t.Fatal(err)
		}
		r, err := NewRegistry(raw)
		if err != nil {
			t.Fatal(err)
		}
		report := Report{Worker: b.Worker, Generation: b.Generation, Sample: Sample{Kind: "other", Group: group, Status: "rejected", ObservedAt: since}}
		if !r.Apply([32]byte{}, []Report{report}, now) {
			t.Fatal("failed to apply probe")
		}
		return r
	}
	if registry(true, "Pro", "PRO").Exhausted(ws, rt, "agy", "pro", nil, now, now) {
		t.Fatal("ambiguous group")
	}
	r := registry(true, "Pro")
	if !r.Exhausted(ws, rt, "agy", "pro", nil, time.Time{}, now) ||
		r.Exhausted(ws, rt, "agy", "Flash", nil, time.Time{}, now) ||
		r.Exhausted(ws, rt, "agy", "gemini-pro", nil, time.Time{}, now) ||
		r.Exhausted(ws, rt, "agy", "", nil, time.Time{}, now) ||
		r.Exhausted(rt, rt, "agy", "Pro", nil, time.Time{}, now) ||
		r.Exhausted(ws, ws, "agy", "Pro", nil, time.Time{}, now) ||
		r.Exhausted(ws, rt, "agy", "Pro", nil, time.Time{}, since.Add(MaxAge)) {
		t.Fatal("unexpected group or binding match")
	}
	r = registry(true, "")
	available := []byte(`{"observed_at":"2026-01-01T00:00:00Z","windows":[{"kind":"other","used_percent":20}]}`)
	if !r.Exhausted(ws, rt, "agy", "", nil, now, now) || r.Exhausted(ws, rt, "codex", "", nil, now, now) || r.Exhausted(ws, rt, "agy", "", available, now, now) {
		t.Fatal("unexpected generic window decision")
	}
	r = registry(false, "")
	native := []byte(`{"observed_at":"2025-12-31T23:59:00Z","windows":[{"kind":"weekly","used_percent":100}]}`)
	previous := []byte(`{"observed_at":"2025-12-31T23:58:59Z","windows":[{"kind":"weekly","used_percent":100}]}`)
	if r.Exhausted(ws, rt, "agy", "", nil, now, now) || !r.Exhausted(ws, rt, "agy", "", native, since, now) ||
		r.Exhausted(ws, rt, "agy", "", previous, now, now) || r.Exhausted(ws, rt, "agy", "", native, since.Add(-time.Second), now) {
		t.Fatal("unexpected consent or registration boundary")
	}
}

func TestPendingQuotaScopedRecovery(t *testing.T) {
	r, bindings, reports, now := routingInputs(t)
	b := bindings[5]
	check := func(model string, at time.Time, prior []QuotaHold, want int) []QuotaHold {
		t.Helper()
		got := r.PendingQuota(b.WorkspaceID, b.RuntimeID, b.Provider, model, nil, at, at, prior)
		if len(got) != want {
			t.Fatalf("%s: holds=%v want=%d", model, got, want)
		}
		return got
	}
	update := func(i int, value float64, at time.Time) {
		t.Helper()
		report := reports[i]
		report.UsedPercent = &value
		report.ObservedAt = at
		if !r.Apply([32]byte{}, []Report{report}, at) {
			t.Fatal("sample rejected")
		}
	}
	prior := check("Pro", now, nil, 1)
	next := now.Add(time.Minute)
	update(11, 100, next)
	both := check("Pro", next, prior, 2)
	check("Flash", next, both, 2)
	check("Flash", next, nil, 0)
	later := next.Add(MaxAge)
	check("Pro", later, both, 2)
	check("Pro", later, nil, 0)
	update(10, 1, later)
	weekly := check("Pro", later, both, 1)
	if weekly[0].Kind != "weekly" || both[0] != prior[0] {
		t.Fatal("lost weekly hold or mutated earlier evidence")
	}
	update(11, 0, later)
	check("Pro", later, weekly, 0)
}
