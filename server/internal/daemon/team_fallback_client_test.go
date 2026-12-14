package daemon

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamFallbackClient(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*terminalTaskReport)
	}{
		{"verified", nil},
		{"different claim", func(r *terminalTaskReport) {
			r.runtimeID = "other"
			r.dispatchedAt = "2026-01-02T03:04:06Z"
		}},
		{"without release", func(r *terminalTaskReport) { r.executionRelease = nil }},
		{"release only", func(r *terminalTaskReport) { r.runtimeID, r.dispatchedAt = "", "" }},
		{"scratch", func(r *terminalTaskReport) { r.workDir = "work"; r.executionRelease.ScratchTaskID = r.taskID }},
		{"other scratch", func(r *terminalTaskReport) { r.workDir = "work"; r.executionRelease.ScratchTaskID = "other" }},
		{"missing scratch", func(r *terminalTaskReport) { r.executionRelease.ScratchTaskID = r.taskID }},
		{"legacy", func(r *terminalTaskReport) { r.executionRelease = nil; r.runtimeID, r.dispatchedAt = "", "" }},
		{"complete", func(r *terminalTaskReport) { r.kind = terminalTaskReportComplete }},
		{"unknown tools", func(r *terminalTaskReport) { r.noToolCallsStarted = false }},
		{"running", func(r *terminalTaskReport) { r.executionRelease.ProcessStopped = false }},
		{"writer held", func(r *terminalTaskReport) { r.executionRelease.WriterReleased = false }},
		{"missing runtime", func(r *terminalTaskReport) { r.executionRelease.RuntimeID = " " }},
		{"missing dispatch", func(r *terminalTaskReport) { r.executionRelease.DispatchedAt = "" }},
		{"invalid dispatch", func(r *terminalTaskReport) { r.executionRelease.DispatchedAt = "invalid" }},
		{"work dir", func(r *terminalTaskReport) { r.workDir = "work" }},
		{"durable dir", func(r *terminalTaskReport) { r.durableWorkDir = "project" }},
		{"branch", func(r *terminalTaskReport) { r.branchName = "feature" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := terminalTaskReport{
				runtimeID: "runtime", dispatchedAt: "2026-01-02T03:04:05.123456+08:00",
				kind: terminalTaskReportFail, taskID: "task", errorMessage: "failed", noToolCallsStarted: true,
				executionRelease: &protocol.TaskExecutionRelease{
					RuntimeID: "runtime", DispatchedAt: "2026-01-02T03:04:05.123456+08:00",
					ProcessStopped: true, WriterReleased: true,
				},
			}
			if tc.change != nil {
				tc.change(&report)
			}
			kind, err := terminalReportKindName(report.kind)
			if err != nil {
				t.Fatal(err)
			}
			bodies := make(chan map[string]any, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodPost || req.URL.Path != "/api/daemon/tasks/task/"+kind {
					t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				}
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				bodies <- body
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			cfg := Config{WorkspacesRoot: t.TempDir(), ServerBaseURL: srv.URL}
			store := newTerminalReportStore(cfg)
			d := &Daemon{client: NewClient(srv.URL), logger: slog.Default()}
			if err := d.sendTerminalTaskReport(t.Context(), report, nil); err != nil {
				t.Fatal(err)
			}
			direct := <-bodies
			assertTerminalClaim(t, direct, Task{StartClaimSupported: report.runtimeID != "", RuntimeID: report.runtimeID, DispatchedAt: report.dispatchedAt})
			if tc.change == nil || tc.name == "scratch" || tc.name == "release only" || tc.name == "different claim" {
				want := map[string]any{"runtime_id": "runtime", "dispatched_at": "2026-01-02T03:04:05.123456+08:00", "process_stopped": true, "writer_released": true}
				if tc.name == "scratch" {
					want["scratch_task_id"] = report.taskID
				}
				if !reflect.DeepEqual(direct["execution_release"], want) || direct["no_tool_calls_started"] != true {
					t.Fatalf("fail body = %v", direct)
				}
			} else if _, ok := direct["execution_release"]; ok {
				t.Fatalf("unexpected release in %v", direct)
			}

			if tc.name == "legacy" {
				if err := store.ensureDir(); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(store.dir, terminalReportFileName(report.taskID))
				if err := os.WriteFile(path, []byte(`{"version":1,"kind":"fail","task_id":"task","error":"failed","no_tool_calls_started":true}`), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := store.enqueue(report); err != nil {
				t.Fatal(err)
			}
			d.terminalReports = newTerminalReportStore(cfg)
			if err := d.terminalReports.enqueue(report); err != nil {
				t.Fatalf("duplicate enqueue: %v", err)
			}
			if tc.change == nil {
				different := report
				different.dispatchedAt = "2026-01-02T03:04:06Z"
				if err := store.enqueue(different); err == nil {
					t.Fatal("accepted conflicting dispatch")
				}
				changed := *report.executionRelease
				changed.RuntimeID = "other"
				conflict := report
				conflict.executionRelease = &changed
				if err := store.enqueue(conflict); err == nil {
					t.Fatal("accepted conflicting release")
				}
				item := pendingTerminalTaskReport{fileName: terminalReportFileName(report.taskID), report: report}
				if _, err := store.recordPermanentRejection(item, http.StatusBadRequest, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if pending, delivered := d.replayPendingTerminalReports(t.Context()); pending != 0 || delivered != 1 {
				t.Fatalf("pending=%d delivered=%d", pending, delivered)
			}
			if replay := <-bodies; !reflect.DeepEqual(replay, direct) {
				t.Fatalf("replay = %v, direct = %v", replay, direct)
			}
		})
	}
}

func assertTerminalClaim(t *testing.T, body map[string]any, task Task) {
	t.Helper()
	runtime, hasRuntime := body["runtime_id"]
	dispatch, hasDispatch := body["dispatched_at"]
	if !task.StartClaimSupported {
		if hasRuntime || hasDispatch {
			t.Fatalf("unexpected claim in %v", body)
		}
	} else if runtime != task.RuntimeID || dispatch != task.DispatchedAt {
		t.Fatalf("wrong claim in %v", body)
	}
}

func TestTeamFallbackUntrackedFailureReplay(t *testing.T) {
	task := Task{ID: "task", StartClaimSupported: true, RuntimeID: "runtime", DispatchedAt: "2026-01-02T03:04:05.123456+08:00"}
	bodies := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/api/daemon/tasks/task/fail" {
			t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bodies <- body
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	cfg := Config{WorkspacesRoot: t.TempDir(), ServerBaseURL: srv.URL}
	d := &Daemon{client: NewClient(srv.URL), logger: slog.Default(), terminalReports: newTerminalReportStore(cfg)}
	d.handleTask(t.Context(), task, nil)
	d.terminalReports = newTerminalReportStore(cfg)
	if pending, delivered := d.replayPendingTerminalReports(t.Context()); pending != 0 || delivered != 1 || len(bodies) != 2 {
		t.Fatalf("pending=%d delivered=%d requests=%d", pending, delivered, len(bodies))
	}
	direct, replay := <-bodies, <-bodies
	assertTerminalClaim(t, direct, task)
	if _, ok := direct["execution_release"]; ok || !reflect.DeepEqual(replay, direct) {
		t.Fatalf("direct=%v replay=%v", direct, replay)
	}
}

func TestTeamFallbackCompletionReplay(t *testing.T) {
	for _, tc := range []struct {
		name           string
		legacy, reject bool
	}{
		{name: "stale acknowledgement"},
		{name: "legacy record", legacy: true},
		{name: "quarantine", reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := Task{ID: "task", StartClaimSupported: !tc.legacy, RuntimeID: "runtime", DispatchedAt: "2026-01-02T03:04:05.123456+08:00"}
			var requests []map[string]any
			var paths []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				requests = append(requests, body)
				paths = append(paths, req.URL.Path)
				if req.URL.Path == "/api/daemon/tasks/task/complete" && (len(requests) < 3 || tc.reject) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"status":"ignored"}`))
			}))
			defer srv.Close()
			cfg := Config{WorkspacesRoot: t.TempDir(), ServerBaseURL: srv.URL}
			now := time.Now()
			d := &Daemon{client: NewClient(srv.URL), logger: slog.Default(), terminalReports: newTerminalReportStore(cfg), terminalReportNow: func() time.Time { return now }}
			d.reportTaskResult(t.Context(), task, TaskResult{Status: "completed", Comment: "result", SessionID: "session"}, d.logger)
			d.terminalReports = newTerminalReportStore(cfg)
			if pending, delivered := d.replayPendingTerminalReports(t.Context()); pending != 1 || delivered != 0 {
				t.Fatalf("second rejection: pending=%d delivered=%d", pending, delivered)
			}
			now = now.Add(terminalReportPermanentRejectionAge)
			wantDelivered := 1
			if tc.reject {
				wantDelivered = 0
			}
			if pending, delivered := d.replayPendingTerminalReports(t.Context()); pending != 0 || delivered != wantDelivered {
				t.Fatalf("final attempt: pending=%d delivered=%d", pending, delivered)
			}
			if pending, delivered := d.replayPendingTerminalReports(t.Context()); pending != 0 || delivered != 0 {
				t.Fatalf("pending=%d delivered=%d", pending, delivered)
			}
			srv.Close()
			want := 3
			if tc.reject {
				want++
			}
			if len(requests) != want {
				t.Fatalf("paths=%v", paths)
			}
			for i, body := range requests {
				assertTerminalClaim(t, body, task)
				if _, ok := body["execution_release"]; ok {
					t.Fatalf("unexpected release: %v", body)
				}
				if i < 3 {
					if paths[i] != "/api/daemon/tasks/task/complete" || body["output"] != "result" || body["session_id"] != "session" || !reflect.DeepEqual(body, requests[0]) {
						t.Fatalf("completion %d: %v", i, body)
					}
				} else if paths[i] != "/api/daemon/tasks/task/fail" {
					t.Fatalf("compensation: %v", paths)
				}
			}
		})
	}
}

func TestTeamProjectStartReceipt(t *testing.T) {
	checkout := protocol.ProjectCheckout{ProjectID: "project", ResourceID: "resource", URL: "https://example.invalid/project.git", Ref: "0123456789abcdef0123456789abcdef01234567"}
	flat := &protocol.ProjectHandoff{Checkout: checkout, Files: []protocol.ProjectEdit{{Path: "pending.txt", BaseBlob: checkout.Ref, Content: []byte("preserve")}}}
	for _, scenario := range []string{"valid", "empty", "changed", "nested", "not negotiated", "project chat", "automation", "plan", "unexpected plan"} {
		t.Run(scenario, func(t *testing.T) {
			expected := flat
			caps := []string{protocol.DaemonCapabilityProjectHandoffV2}
			if scenario == "automation" {
				caps = append(caps, protocol.DaemonCapabilityProjectAutopilotV1)
			}
			if scenario == "project chat" {
				caps = append(caps, protocol.DaemonCapabilityProjectChatV1)
			}
			if scenario == "plan" || scenario == "unexpected plan" {
				expected = &protocol.ProjectHandoff{Checkout: checkout, Plan: protocol.ProjectPlan{{Status: "pending", Priority: "low", Content: "Finish review"}}}
			}
			if scenario == "plan" {
				caps = append(caps, protocol.DaemonCapabilityProjectPlanV1)
			}
			if scenario == "nested" || scenario == "not negotiated" {
				expected = &protocol.ProjectHandoff{Checkout: checkout, Files: []protocol.ProjectEdit{{Path: "src/pending.txt", Created: true, CreatedParents: 1, Content: []byte("nested")}}}
			}
			if scenario == "nested" {
				caps = append(caps, protocol.DaemonCapabilityProjectDirectoriesV1)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Capabilities []string `json:"capabilities"`
				}
				if json.NewDecoder(r.Body).Decode(&body) != nil || !reflect.DeepEqual(body.Capabilities, caps) {
					t.Error("missing receipt negotiation")
				}
				out := map[string]any{}
				switch scenario {
				case "valid", "nested", "not negotiated", "project chat", "automation", "plan", "unexpected plan":
					out["project_handoff"] = expected
				case "changed":
					out["project_handoff"] = &protocol.ProjectHandoff{Checkout: checkout}
				}
				_ = json.NewEncoder(w).Encode(out)
			}))
			defer srv.Close()
			task := Task{ID: "task", RuntimeID: "worker", DispatchedAt: "2026-01-02T03:04:05Z", StartClaimSupported: true, ProjectHandoff: &protocol.ProjectHandoff{Checkout: checkout}, ProjectHandoffDigest: expected.Digest(), ProjectDirectoriesSupported: scenario == "nested", ProjectPlanSupported: scenario == "plan"}
			if scenario == "automation" {
				task.AutopilotRunID = "run"
			}
			if scenario == "project chat" {
				task.ChatSessionID = "chat"
			}
			_, err := NewClient(srv.URL).StartTask(t.Context(), task)
			if scenario == "valid" || scenario == "plan" || scenario == "nested" || scenario == "project chat" || scenario == "automation" {
				if err != nil || task.ProjectHandoff.Digest() != expected.Digest() {
					t.Fatal("authorized project work was lost")
				}
			} else if err == nil || len(task.ProjectHandoff.Files) != 0 || len(task.ProjectHandoff.Plan) != 0 {
				t.Fatal("accepted missing or inconsistent project work")
			}
		})
	}
}
