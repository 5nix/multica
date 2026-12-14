package teamquota

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"
)

func percent(v float64) *float64 { return &v }

func TestSyntheticSubscriptions(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	session, week := now.Add(5*time.Hour), now.Add(7*24*time.Hour)
	type want struct {
		group, kind, state string
		remaining          *float64
	}
	for _, tc := range []struct {
		name    string
		samples []Sample
		windows []want
	}{
		{"Claude A", []Sample{
			{Kind: "weekly", UsedPercent: percent(15), ObservedAt: now, ResetsAt: &week},
			{Kind: "session", UsedPercent: percent(0), ObservedAt: now, ResetsAt: &session},
		}, []want{{"", "session", "available", percent(100)}, {"", "weekly", "available", percent(85)}}},
		{"Claude B", []Sample{
			{Kind: "weekly_sonnet", Status: "not_started", ObservedAt: now},
			{Kind: "weekly_opus", Status: "rejected", ObservedAt: now},
		}, []want{{"", "weekly_opus", "exhausted", nil}, {"", "weekly_sonnet", "not_started", nil}}},
		{"Claude C", []Sample{
			{Kind: "session", Status: "warning", UsedPercent: percent(99.5), ObservedAt: now},
		}, []want{{"", "session", "available", percent(0.5)}}},
		{"Codex A", []Sample{
			{Kind: "weekly", UsedPercent: percent(100), ObservedAt: now},
		}, []want{{"", "weekly", "exhausted", percent(0)}}},
		{"Codex B", []Sample{
			{Kind: "session", Status: "allowed", ObservedAt: now},
		}, []want{{"", "session", "unknown", nil}}},
		{"AGY", []Sample{
			{Group: "pro", Kind: "other", Status: "rejected", ObservedAt: now},
			{Group: "flash", Kind: "other", Status: "allowed", UsedPercent: percent(30), ObservedAt: now},
			{Group: "basic", Kind: "other", Status: "unknown", UsedPercent: percent(100), ObservedAt: now},
		}, []want{{"basic", "other", "unknown", nil}, {"flash", "other", "available", percent(70)}, {"pro", "other", "exhausted", nil}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Aggregate(tc.samples, now)
			if len(got) != len(tc.windows) {
				t.Fatalf("windows: %+v", got)
			}
			for i, w := range got {
				actual := want{w.Group, w.Kind, w.State, w.RemainingPercent}
				if !reflect.DeepEqual(actual, tc.windows[i]) {
					t.Errorf("window %d: %+v, want %+v", i, actual, tc.windows[i])
				}
			}
		})
	}
}

func TestLatestObservation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	event := Sample{Source: "event", Kind: "session", Status: "rejected", ObservedAt: now.Add(-time.Minute)}
	older := Sample{Source: "native", Kind: "session", UsedPercent: percent(20), ObservedAt: now.Add(-2 * time.Minute)}
	tie := older
	tie.ObservedAt = event.ObservedAt
	unread := Sample{Source: "probe", Kind: "session", Status: "unknown", ObservedAt: now}
	future := older
	future.ObservedAt = now.Add(time.Nanosecond)
	prediction := older
	prediction.Source = "prediction"
	prediction.ObservedAt = now
	for _, samples := range [][]Sample{
		{event, older, tie, unread, future, prediction},
		{prediction, unread, older, event, tie, future},
	} {
		got := Aggregate(samples, now)
		if len(got) != 1 || got[0].State != "exhausted" || !got[0].ObservedAt.Equal(event.ObservedAt) || !got[0].ExpiresAt.Equal(event.ObservedAt.Add(MaxAge)) {
			t.Fatalf("lost observation: %+v", got)
		}
	}
	newer := older
	newer.ObservedAt = now
	for _, samples := range [][]Sample{{tie, event}, {event, newer}} {
		if got := Aggregate(samples, now); len(got) != 1 || got[0].State != "available" {
			t.Fatalf("unexpected overwrite: %+v", got)
		}
	}
}

func TestExpiry(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	reset := start.Add(time.Minute)
	for _, r := range []*time.Time{nil, &reset} {
		end := start.Add(MaxAge)
		if r != nil {
			end = *r
		}
		s := Sample{Kind: "weekly", UsedPercent: percent(100), ObservedAt: start, ResetsAt: r}
		before := Aggregate([]Sample{s}, end.Add(-time.Nanosecond))[0]
		if before.State != "exhausted" || !before.ExpiresAt.Equal(end) || !reflect.DeepEqual(before.ResetsAt, r) {
			t.Fatalf("before expiry: %+v", before)
		}
		for _, now := range []time.Time{end, end.Add(time.Second)} {
			got := Aggregate([]Sample{s}, now)[0]
			if got.State != "unknown" || got.RemainingPercent != nil {
				t.Fatalf("expired: %+v", got)
			}
		}
	}
}

func TestInvalidSamples(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bad := []Sample{
		{Kind: "session"},
		{Kind: "daily", ObservedAt: now},
		{Kind: "weekly", Status: "predicted", ObservedAt: now},
		{Kind: "weekly", Source: "prediction", UsedPercent: percent(100), ObservedAt: now},
		{Kind: "weekly", Status: "rejected", ObservedAt: now.Add(time.Nanosecond)},
	}
	for _, p := range []float64{-1, 101, math.NaN(), math.Inf(1), math.Inf(-1)} {
		bad = append(bad, Sample{Kind: "session", UsedPercent: percent(p), ObservedAt: now})
	}
	for _, s := range bad {
		if ValidSample(s, now) {
			t.Errorf("accepted %+v", s)
		}
	}
	if got := Aggregate(bad, now); len(got) != 0 {
		t.Fatalf("invalid windows: %+v", got)
	}
}

func TestPublicJSON(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var s Sample
	if err := json.Unmarshal([]byte(`{"group":"","kind":"weekly","used_percent":100,"status":"unknown","observed_at":"2026-01-01T00:00:00Z","resets_at":"2026-01-01T01:00:00Z","source":"probe"}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.Source != "probe" || s.UsedPercent == nil || *s.UsedPercent != 100 {
		t.Fatalf("sample: %+v", s)
	}
	got, err := json.Marshal(Aggregate([]Sample{s}, now))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `[{"group":"","kind":"weekly","state":"unknown","observed_at":"2026-01-01T00:00:00Z","resets_at":"2026-01-01T01:00:00Z","expires_at":"2026-01-01T00:15:00Z"}]` {
		t.Fatalf("public response: %s", got)
	}
}
