package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

const quotaFrame = `{"type":"result","subtype":"success","is_error":true,"session_id":"s","result":"You've hit your limit · resets 5pm (UTC)"}`

func TestClaudeQuotaHistory(t *testing.T) {
	const init = `{"type":"control_response","response":{"subtype":"success","request_id":"multica-supplement-initialize","response":{}}}`
	const start = `{"type":"command_lifecycle","state":"started","command_uuid":"c"}`
	const done = `{"type":"command_lifecycle","state":"completed","command_uuid":"c"}`
	const assistant = `{"type":"assistant","error":"rate_limit","is_api_error_message":true,"request_id":"r","message":{"model":"<synthetic>","role":"assistant","stop_reason":"stop_sequence","content":[{"type":"text","text":"You've hit your limit · resets 5pm (UTC)"}]}}`
	with := func(extra string) string { return strings.TrimSuffix(quotaFrame, "}") + "," + extra + "}" }
	for _, tc := range []struct {
		name   string
		frames []string
		want   bool
	}{
		{"native", []string{init, start, `{"type":"system","subtype":"init","session_id":"s"}`, `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected"}}`, assistant, with(`"num_turns":1,"stop_reason":"stop_sequence","terminal_reason":"api_error","api_error_status":429,"subagent_stats":{"spawned":0,"requested":{"background":0},"by_type":{}},"usage":{"server_tool_use":{"web_search_requests":0}},"permission_denials":[]`), done}, true},
		{"wrong init", []string{strings.Replace(init, claudeSupplementInitializeID, "other", 1), start, quotaFrame}, false},
		{"second response", []string{init, init, quotaFrame}, false},
		{"request", []string{init, `{"type":"control_request","request":{"subtype":"hook_callback"}}`, quotaFrame}, false},
		{"different command", []string{init, strings.Replace(start, `"c"`, `"other"`, 1), quotaFrame}, false},
		{"different session", []string{init, `{"type":"system","subtype":"init","session_id":"other"}`, quotaFrame}, false},
		{"partial tool", []string{init, `{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use"}}}`, quotaFrame}, false},
		{"mixed content", []string{init, strings.Replace(assistant, `[{`, `[{"type":"tool_use"},{`, 1), quotaFrame}, false},
		{"subagent", []string{init, with(`"subagent_stats":{"requested":{"background":1}}`)}, false},
		{"server tool", []string{init, with(`"usage":{"server_tool_use":{"web_search_requests":1}}`)}, false},
		{"model tool", []string{init, with(`"modelUsage":{"m":{"webSearchRequests":1}}`)}, false},
		{"denied", []string{init, with(`"permission_denials":[{}]`)}, false},
		{"queued", []string{init, with(`"queued_turn_count":1`)}, false},
		{"parent", []string{init, with(`"parent_tool_use_id":"p"`)}, false},
		{"success", []string{init, strings.Replace(quotaFrame, "true", "false", 1)}, false},
		{"other error", []string{init, strings.Replace(quotaFrame, "You've hit your limit", "bad input", 1)}, false},
		{"unknown field", []string{init, with(`"action":{}`)}, false},
		{"duplicate field", []string{init, with(`"type":"result"`)}, false},
		{"late output", []string{init, start, quotaFrame, done, assistant}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newClaudeQuotaHistory(Config{}, ExecOptions{EnableTaskSupplement: true}, "c")
			ok := true
			for _, line := range tc.frames {
				var m claudeSDKMessage
				if err := json.Unmarshal([]byte(line), &m); err != nil {
					t.Fatal(err)
				}
				if !h.observe([]byte(line), m) {
					ok = false
					break
				}
			}
			if got := ok && h.result; got != tc.want {
				t.Fatalf("evidence = %v, want %v", got, tc.want)
			}
		})
	}
}
