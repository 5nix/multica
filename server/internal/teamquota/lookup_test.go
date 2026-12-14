package teamquota

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func routingInputs(t testing.TB) (*Registry, []Binding, []Report, time.Time) {
	t.Helper()
	ws := pgtype.UUID{Valid: true, Bytes: [16]byte{1}}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var bindings []Binding
	var reports []Report
	for i, provider := range []string{"claude", "claude", "claude", "codex", "codex", "agy"} {
		rt := pgtype.UUID{Valid: true, Bytes: [16]byte{byte(i + 2)}}
		label := fmt.Sprintf("worker-%d", i)
		b := Binding{WorkspaceID: ws, RuntimeID: rt, LoginOwnerID: ws, Alias: label, Worker: label, Generation: 1, Provider: provider, Since: now.Add(-time.Hour), ShareSummary: true}
		groups := []string{""}
		if provider == "agy" {
			b.Groups = []string{"Pro", "Flash", "Small"}
			groups = b.Groups
		}
		bindings = append(bindings, b)
		for _, group := range groups {
			for _, kind := range []string{"session", "weekly"} {
				used := 25.0
				if group == "Pro" && kind == "session" {
					used = 100
				}
				reset := now.Add(time.Hour)
				reports = append(reports, Report{Worker: label, Generation: 1, Sample: Sample{Group: group, Kind: kind, UsedPercent: &used, ObservedAt: now, ResetsAt: &reset}})
			}
		}
	}
	raw, err := json.Marshal([]any{map[string]any{"token_sha256": strings.Repeat("0", 64), "bindings": bindings}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRegistry(raw)
	if err != nil || !r.Apply([32]byte{}, reports, now) {
		t.Fatal("could not initialize routing fixture", err)
	}
	return r, bindings, reports, now
}

func TestRegistrySnapshotsDoNotAlias(t *testing.T) {
	r, bindings, reports, now := routingInputs(t)
	b := bindings[5]
	*reports[10].UsedPercent = 1
	*reports[10].ResetsAt = now
	snapshot := r.Snapshot(b.WorkspaceID)[5]
	if *snapshot.Samples[0].UsedPercent != 100 || !snapshot.Samples[0].ResetsAt.After(now) {
		t.Error("report mutation affected stored observation")
	}
	snapshot.Groups[0] = "changed"
	*snapshot.Samples[0].UsedPercent = 0
	*snapshot.Samples[0].ResetsAt = now
	login, ok := r.LoginMonitor(b.WorkspaceID, b.RuntimeID, b.Provider)
	if !ok || login.Groups[0] != "Pro" {
		t.Error("snapshot mutated login configuration")
	}
	login.Groups[0] = "other"
	binding, ok := r.LoginBinding([32]byte{}, b.Worker, b.Generation)
	if !ok || binding.Groups[0] != "Pro" {
		t.Error("monitor mutated login binding")
	}
	binding.Groups[0] = "changed"
	if !r.Exhausted(b.WorkspaceID, b.RuntimeID, b.Provider, "Pro", nil, now, now) {
		t.Fatal("caller changed routing decision")
	}
}

func BenchmarkTeamQuotaLookup(b *testing.B) {
	r, bindings, _, now := routingInputs(b)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		target := bindings[i%len(bindings)]
		if r.Exhausted(target.WorkspaceID, target.RuntimeID, target.Provider, "Pro", nil, now, now) != (target.Provider == "agy") {
			b.Fatal("unexpected route")
		}
	}
}
