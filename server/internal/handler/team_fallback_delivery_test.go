package handler

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestFallbackDeliveryMatchesLockedSettings(t *testing.T) {
	rt := db.AgentRuntime{ID: parseUUID("00000000-0000-4000-8000-000000000001"), Provider: "codex"}
	a := db.Agent{
		ID: parseUUID("00000000-0000-4000-8000-000000000002"), RuntimeID: rt.ID,
		Model:         pgtype.Text{String: "gpt-test", Valid: true},
		ThinkingLevel: pgtype.Text{String: "high", Valid: true},
		ServiceTier:   pgtype.Text{String: "priority", Valid: true},
		RuntimeConfig: []byte("{}"),
	}
	resp := AgentTaskResponse{
		AgentID: uuidToString(a.ID), RuntimeID: uuidToString(rt.ID),
		Agent: &TaskAgentData{ID: uuidToString(a.ID), Model: "gpt-test", ThinkingLevel: "high", ServiceTier: "priority"},
	}
	if !fallbackDeliveryMatches(&resp, a, rt) {
		t.Fatal("matching execution settings rejected")
	}
	for name, change := range map[string]func(*AgentTaskResponse){
		"agent":    func(r *AgentTaskResponse) { r.Agent = nil },
		"runtime":  func(r *AgentTaskResponse) { r.RuntimeID = "" },
		"model":    func(r *AgentTaskResponse) { r.Agent.Model = "gpt-other" },
		"thinking": func(r *AgentTaskResponse) { r.Agent.ThinkingLevel = "low" },
		"tier":     func(r *AgentTaskResponse) { r.Agent.ServiceTier = "" },
		"config":   func(r *AgentTaskResponse) { r.Agent.RuntimeConfig = []byte(`{"model_override":"other"}`) },
		"override": func(r *AgentTaskResponse) { r.ModelOverride = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			got, data := resp, *resp.Agent
			got.Agent = &data
			change(&got)
			if fallbackDeliveryMatches(&got, a, rt) {
				t.Fatal("changed execution settings accepted")
			}
		})
	}
}
