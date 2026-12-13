//go:build !windows

package daemon

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

func TestTeamFallbackRunner(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	fake := filepath.Join(t.TempDir(), "traecli")
	const script = `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"mcpCapabilities":{"http":true,"sse":true}}}}\n' "$id" ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"ses_new"}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses_new","update":{"sessionUpdate":"usage_update","used":1,"size":32}}}'
      printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"Internal error","data":{"message":"stream disconnected before completion: llm response empty stream","trae_stream_errors":[{"trae_error_info":{"response_stream_disconnected":{"http_status_code":null}}}]}}}\n' "$id"
      exit 0 ;;
  esac
done
`
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*Task)
	}{
		{"supported", nil},
		{"legacy", func(task *Task) { task.ExecutionReleaseSupported = false }},
		{"unfenced start", func(task *Task) { task.StartClaimSupported = false }},
		{"project", func(task *Task) { task.ProjectID = "project" }},
		{"repos", func(task *Task) { task.Repos = []RepoData{{}} }},
		{"custom environment", func(task *Task) { task.Agent.CustomEnv = map[string]string{"TEST_VALUE": "fixture"} }},
		{"prior work", func(task *Task) { task.PriorWorkDir = filepath.Join(t.TempDir(), "missing") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const agentID = "145b39bb-469b-4776-a1e9-10af2055dbb9"
			task := Task{
				ID:          "71e45692-4063-40ce-98cc-ab6e3a1853eb",
				WorkspaceID: "a67b89e6-43f1-43d9-abec-233ee849c972",
				IssueID:     "7c690c48-ba59-40cc-aad9-32853c6c0343",
				RuntimeID:   "18d1e9dd-acc5-4567-b279-f1747e46e06f",
				AgentID:     agentID, Agent: &AgentData{ID: agentID, Name: "test"},
				AuthToken:                 "mat_test",
				DispatchedAt:              "2026-01-02T03:04:05.123456Z",
				StartClaimSupported:       true,
				ExecutionReleaseSupported: true,
			}
			if tc.mutate != nil {
				tc.mutate(&task)
			}
			failures := make(chan map[string]any, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/api/daemon/tasks/"+task.ID+"/fail" {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					select {
					case failures <- body:
					default:
						t.Error("duplicate failure report")
					}
				}
				_, _ = io.WriteString(w, "{}")
			}))
			defer srv.Close()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			d := &Daemon{
				client: NewClient(srv.URL), logger: logger,
				workspaces:     make(map[string]*workspaceState),
				runtimeIndex:   map[string]Runtime{task.RuntimeID: {ID: task.RuntimeID, Provider: "traecli"}},
				activeEnvRoots: make(map[string]int),
				cfg: Config{
					WorkspacesRoot: t.TempDir(), AgentTimeout: 5 * time.Second, ServerBaseURL: srv.URL,
					Agents: map[string]AgentEntry{"traecli": {Path: fake}},
				},
			}
			result, err := d.runTask(t.Context(), task, "traecli", 0, logger)
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != "blocked" || !strings.Contains(result.Comment, "stream disconnected before completion") || !result.NoToolCallsStarted {
				t.Fatalf("expected a tool-free stream disconnect, got %+v", result)
			}
			d.reportTaskResult(t.Context(), task, result, logger)
			var body map[string]any
			select {
			case body = <-failures:
			default:
				t.Fatal("missing failure report")
			}
			assertTerminalClaim(t, body, task)
			if result.WorkDir == "" || body["work_dir"] != result.WorkDir || body["no_tool_calls_started"] != true {
				t.Fatalf("work dir = %q, failure report = %v", result.WorkDir, body)
			}
			if tc.mutate != nil {
				if _, ok := body["execution_release"]; ok {
					t.Fatalf("unexpected release: %v", body)
				}
				return
			}
			meta, err := execenv.ReadGCMeta(result.EnvRoot)
			if err != nil || meta == nil || meta.TaskID != task.ID || meta.IssueID != task.IssueID {
				t.Fatalf("missing final metadata: %+v, %v", meta, err)
			}
			release, _ := body["execution_release"].(map[string]any)
			if release["runtime_id"] != task.RuntimeID || release["dispatched_at"] != task.DispatchedAt || release["scratch_task_id"] != task.ID || release["process_stopped"] != true || release["writer_released"] != true {
				t.Fatalf("missing or invalid execution release: %v", body)
			}
		})
	}
}
