package agent

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// The stdout reader owns this history through EOF, including frames emitted
// after a pooled process has detached its turn. Once uncertain, stop tracking.
type claudeQuotaHistory struct {
	command, session, assistant                         string
	handshake, queued, started, init, result, completed bool
}

func newClaudeQuotaHistory(cfg Config, opts ExecOptions, command string) *claudeQuotaHistory {
	if opts.ResumeExpected || opts.ResumeSessionID != "" || opts.SkillInvocation != nil ||
		len(cfg.LaunchPrefix)+len(opts.ExtraArgs)+len(opts.CustomArgs) != 0 {
		return nil
	}
	return &claudeQuotaHistory{command: command, handshake: opts.EnableTaskSupplement}
}

// The regular SDK decoder tolerates extensions and duplicate keys. Evidence
// requires unambiguous fields, even when the last value looks harmless.
func claudeQuotaFields(raw []byte, allowed ...string) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		tok, err := d.Token()
		key, ok := tok.(string)
		if err != nil || !ok || seen[key] || (len(allowed) > 0 && !slices.Contains(allowed, key)) {
			return false
		}
		seen[key] = true
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return false
		}
	}
	return true
}

func (h *claudeQuotaHistory) observe(raw []byte, m claudeSDKMessage) bool {
	if h.completed || m.ParentToolUseID != "" || !utf8.Valid(raw) {
		return false
	}
	if m.SessionID != "" {
		if h.session != "" && h.session != m.SessionID {
			return false
		}
		h.session = m.SessionID
	}
	fields := func(names ...string) bool {
		return claudeQuotaFields(raw, append(names, "type", "session_id", "uuid", "parent_tool_use_id", "timestamp")...)
	}
	if h.handshake {
		var response struct {
			Subtype   string                     `json:"subtype"`
			RequestID string                     `json:"request_id"`
			Payload   map[string]json.RawMessage `json:"response"`
		}
		h.handshake = false
		return m.Type == "control_response" && fields("response") &&
			claudeQuotaFields(m.Response, "subtype", "request_id", "response") &&
			json.Unmarshal(m.Response, &response) == nil && response.Subtype == "success" && response.RequestID == claudeSupplementInitializeID
	}
	// Some versions acknowledge completion after the terminal result.
	if m.Type == "command_lifecycle" {
		if m.CommandUUID != h.command || !fields("command_uuid", "state") {
			return false
		}
		switch m.State {
		case "queued":
			if h.queued || h.started || h.result {
				return false
			}
			h.queued = true
		case "started":
			if h.started || h.result {
				return false
			}
			h.started = true
		case "completed":
			if !h.started || !h.result {
				return false
			}
			h.completed = true
		default:
			return false
		}
		return true
	}
	if h.result {
		return false
	}
	switch m.Type {
	case "system":
		if h.init || m.Subtype != "init" || h.assistant != "" {
			return false
		}
		h.init = true
		return fields("subtype", "cwd", "tools", "mcp_servers", "model", "permissionMode",
			"slash_commands", "apiKeySource", "claude_code_version", "output_style", "agents",
			"skills", "plugins", "fast_mode_state",
			"fast_mode_disabled_reason", "betas")
	case "rate_limit_event":
		_, ok := parseClaudeRateLimitEvent(m.RateLimitInfo)
		return ok && fields("rate_limit_info")
	case "assistant":
		if h.assistant != "" || !fields("error", "message", "request_id", "is_api_error_message") {
			return false
		}
		h.assistant = claudeQuotaAssistant(raw, m.Message)
		return h.assistant != ""
	case "result":
		h.result = true
		return m.IsError && strings.TrimSpace(m.SessionID) != "" && (!h.queued || h.started) &&
			(m.Subtype == "success" || m.Subtype == "error_during_execution" || m.Subtype == "") &&
			(m.TerminalReason == "" || m.TerminalReason == "api_error") && claudeQuotaStop(m.StopReason) &&
			m.NumTurns >= 0 && m.NumTurns <= 1 && (h.assistant == "" || h.assistant == m.ResultText) &&
			taskfailure.Classify(m.ResultText) == taskfailure.ReasonAgentProviderQuotaLimit &&
			fields("subtype", "is_error", "result", "terminal_reason", "stop_reason", "duration_ms", "duration_api_ms",
				"num_turns", "total_cost_usd", "usage", "modelUsage", "fast_mode_state",
				"stop_sequence", "permission_denials", "api_error_status",
				"subagent_stats", "fast_mode_disabled_reason", "queued_turn_count", "result_index") &&
			claudeQuotaMetadata(raw)
	default:
		return false
	}
}

// A native quota error can be repeated as a single synthetic text block.
func claudeQuotaAssistant(raw, message []byte) string {
	var a struct {
		Error    string `json:"error"`
		APIError *bool  `json:"is_api_error_message"`
	}
	var msg struct {
		Usage   json.RawMessage   `json:"usage"`
		Role    string            `json:"role"`
		Content []json.RawMessage `json:"content"`
		Stop    string            `json:"stop_reason"`
	}
	var block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &a) != nil || a.Error != "rate_limit" || (a.APIError != nil && !*a.APIError) {
		return ""
	}
	if !claudeQuotaFields(message, "diagnostics", "container", "id", "type", "role", "model", "content", "stop_reason", "stop_sequence", "usage",
		"context_management", "stop_details") ||
		json.Unmarshal(message, &msg) != nil || msg.Role != "assistant" || len(msg.Content) != 1 || !claudeQuotaStop(msg.Stop) || !claudeQuotaUsage(msg.Usage) {
		return ""
	}
	if !claudeQuotaFields(msg.Content[0], "type", "text") || json.Unmarshal(msg.Content[0], &block) != nil || block.Type != "text" {
		return ""
	}
	return block.Text
}

func claudeQuotaStop(reason string) bool {
	return reason == "" || reason == "end_turn" || reason == "stop_sequence"
}

func claudeQuotaMetadata(raw []byte) bool {
	var result struct {
		Denials   []json.RawMessage `json:"permission_denials"`
		Queued    int               `json:"queued_turn_count"`
		Index     int               `json:"result_index"`
		Status    int               `json:"api_error_status"`
		Subagents json.RawMessage   `json:"subagent_stats"`
		Usage     json.RawMessage   `json:"usage"`
		Models    json.RawMessage   `json:"modelUsage"`
	}
	if json.Unmarshal(raw, &result) != nil || len(result.Denials) != 0 || result.Queued != 0 || result.Index != 0 ||
		(result.Status != 0 && result.Status != 429 && result.Status != 402) || !claudeQuotaUsage(result.Usage) || !claudeZeroCounters(result.Subagents) {
		return false
	}
	if len(result.Models) == 0 {
		return true
	}
	var models map[string]json.RawMessage
	if !claudeQuotaFields(result.Models) || json.Unmarshal(result.Models, &models) != nil {
		return false
	}
	for _, model := range models {
		var usage struct {
			Search int `json:"webSearchRequests"`
		}
		if !claudeQuotaFields(model, "inputTokens", "outputTokens", "thinkingTokens", "cacheReadInputTokens", "cacheCreationInputTokens",
			"webSearchRequests", "costUSD", "contextWindow",
			"maxOutputTokens", "canonicalModel", "provider", "costBasis") || json.Unmarshal(model, &usage) != nil || usage.Search != 0 {
			return false
		}
	}
	return true
}

func claudeQuotaUsage(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var usage struct {
		Tools      json.RawMessage   `json:"server_tool_use"`
		Iterations []json.RawMessage `json:"iterations"`
	}
	return claudeQuotaFields(raw, "input_tokens", "output_tokens", "output_tokens_details", "cache_creation_input_tokens", "cache_read_input_tokens",
		"server_tool_use", "service_tier", "cache_creation", "inference_geo", "iterations", "speed") &&
		json.Unmarshal(raw, &usage) == nil && len(usage.Iterations) == 0 && claudeZeroCounters(usage.Tools)
}

// Both server_tool_use and subagent_stats contain nested counter objects.
// Inspect every value, including repeated keys and newly introduced counters.
func claudeZeroCounters(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	for depth := 1; depth > 0; {
		for d.More() {
			if _, err := d.Token(); err != nil {
				return false
			}
			value, err := d.Token()
			if err != nil {
				return false
			}
			if value == json.Delim('{') {
				depth++
			} else if value != float64(0) {
				return false
			}
		}
		if _, err := d.Token(); err != nil {
			return false
		}
		depth--
	}
	return true
}
