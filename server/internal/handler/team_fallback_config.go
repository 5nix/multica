package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/teamfallback"
	"github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// These checks consume trusted snapshots after native request authorization.
// They do not register a route or enable dispatch. Callers must reload the
// agent and revision under the agent lock, including for legacy updates.
var (
	errFallbackForbidden = errors.New("agent configuration access denied")
	errFallbackVersion   = errors.New("stale agent configuration")
	errFallbackInvalid   = errors.New("invalid runtime, model or thinking level")
	errFallbackPortable  = errors.New("agent settings cannot be shared across providers")
	errFallbackWeb       = errors.New("请在 Web 端修改此智能体的运行配置")
)

func writeFallbackWebRequired(w http.ResponseWriter) {
	writeJSON(w, http.StatusConflict, map[string]string{
		"reason_code": "agent_fallback_web_required", "error": errFallbackWeb.Error(),
	})
}

func fallbackManager(a db.Agent, actor db.Member) bool {
	return a.WorkspaceID.Valid && actor.WorkspaceID == a.WorkspaceID && actor.UserID.Valid &&
		(roleAllowed(actor.Role, "owner", "admin") || actor.Role == "member" && actor.UserID == a.OwnerID)
}

func fallbackPrimary(a db.Agent) teamfallback.Row {
	return teamfallback.Row{RuntimeID: uuidToString(a.RuntimeID), Model: a.Model.String, ThinkingLevel: a.ThinkingLevel.String}
}

type fallbackTarget struct {
	runtime db.AgentRuntime
	models  []ModelEntry
}

func (t fallbackTarget) supports(row teamfallback.Row) bool {
	if t.runtime.Provider == "" || strings.TrimSpace(row.Model) != row.Model ||
		agent.ModelKnownIncompatibleWithProvider(t.runtime.Provider, row.Model) ||
		!agent.IsKnownThinkingValue(t.runtime.Provider, row.ThinkingLevel) {
		return false
	}
	if row.Model == "" {
		return row.ThinkingLevel == ""
	}
	for _, model := range t.models {
		if model.ID == row.Model {
			return row.ThinkingLevel == "" || model.Thinking != nil && slices.ContainsFunc(model.Thinking.SupportedLevels,
				func(level ThinkingLevel) bool { return level.Value == row.ThinkingLevel })
		}
	}
	return false
}

func fallbackHasOverrides(a db.Agent) bool {
	for _, raw := range [][]byte{a.RuntimeConfig, a.CustomArgs, a.CustomEnv, a.McpConfig} {
		switch strings.TrimSpace(string(raw)) {
		case "", "null", "{}", "[]":
		default:
			return true
		}
	}
	return a.ServiceTier.String != "" || len(a.CustomArgsSealed)+len(a.CustomEnvSealed)+len(a.McpConfigSealed) != 0 ||
		len(a.ComposioToolkitAllowlist) != 0
}

// primary is the proposed native projection, independent of the ordered rows.
// Include the old runtime in targets so replacing the entire list cannot
// silently carry provider-specific settings to a new primary.
func validateFallbackSave(a db.Agent, actor, owner db.Member, current, expected int64, primary teamfallback.Row, rows []teamfallback.Row, targets map[string]fallbackTarget) error {
	if !fallbackManager(a, actor) || !a.OwnerID.Valid || owner.UserID != a.OwnerID ||
		owner.WorkspaceID != a.WorkspaceID || !roleAllowed(owner.Role, "owner", "admin", "member") {
		return errFallbackForbidden
	}
	for _, row := range rows {
		rt := targets[row.RuntimeID].runtime
		if !rt.ID.Valid || uuidToString(rt.ID) != row.RuntimeID || rt.WorkspaceID != a.WorkspaceID ||
			!service.RuntimeAllowsUser(rt, actor.UserID) || !service.RuntimeAllowsUser(rt, owner.UserID) {
			return errFallbackForbidden
		}
	}
	if current != expected {
		return errFallbackVersion
	}
	if len(rows) == 0 || rows[0] != primary {
		return errFallbackInvalid
	}
	old := targets[uuidToString(a.RuntimeID)].runtime
	overrides := fallbackHasOverrides(a)
	seen := make(map[[2]string]bool, len(rows))
	for _, row := range rows {
		key := [2]string{row.RuntimeID, row.Model}
		if seen[key] {
			return errFallbackInvalid
		}
		seen[key] = true
		target := targets[row.RuntimeID]
		if !target.supports(row) {
			return errFallbackInvalid
		}
		if overrides && (old.ID != a.RuntimeID || old.WorkspaceID != a.WorkspaceID || old.Provider != target.runtime.Provider) {
			return errFallbackPortable
		}
	}
	return nil
}

// On success callers must use the sanitized request and raw fields together.
// Even an identical runtime_id would enter the native queue migration branch.
func guardFallbackLegacy(a db.Agent, actor db.Member, rows []teamfallback.Row, req *UpdateAgentRequest, raw map[string]json.RawMessage) error {
	if !fallbackManager(a, actor) {
		return errFallbackForbidden
	}
	if len(rows) < 2 {
		return nil
	}
	first := fallbackPrimary(a)
	if first != rows[0] {
		return errFallbackWeb
	}
	echo := map[string]string{"runtime_id": first.RuntimeID, "model": first.Model, "thinking_level": first.ThinkingLevel, "service_tier": a.ServiceTier.String}
	var remove []string
	for key, value := range raw {
		for field, expected := range echo {
			if strings.EqualFold(key, field) {
				var got *string
				if json.Unmarshal(value, &got) != nil || got == nil || *got != expected {
					return errFallbackWeb
				}
				remove = append(remove, key)
			}
		}
		for _, field := range []string{"runtime_config", "custom_args", "custom_env", "mcp_config", "composio_toolkit_allowlist"} {
			if strings.EqualFold(key, field) {
				return errFallbackWeb
			}
		}
	}
	for _, key := range remove {
		delete(raw, key)
	}
	req.RuntimeID, req.Model, req.ThinkingLevel, req.ServiceTier = nil, nil, nil, nil
	return nil
}
