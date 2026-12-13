package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTeamManagedCLIUpdates(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	daemon := uuid.NewString()
	registry, err := teammanaged.Parse(testUserID + ":" + daemon)
	if err != nil {
		t.Fatal(err)
	}
	h := testHandler
	previous, store := h.TeamManaged, h.UpdateStore
	h.TeamManaged, h.UpdateStore = registry, NewInMemoryUpdateStore()
	t.Cleanup(func() { h.TeamManaged, h.UpdateStore = previous, store })

	runtime := func(machine, provider string) string {
		return dbfx.Runtime(t, "Same name", testutil.Cols{"daemon_id": machine, "provider": provider, "runtime_mode": "local"})
	}
	first, second := runtime(daemon, "provider1"), runtime(daemon, "provider2")
	personal := runtime(uuid.NewString(), "provider1")
	otherWorkspace := dbfx.Workspace(t, "Other workspace", "managed-"+uuid.NewString())
	dbfx.Member(t, otherWorkspace, testUserID, "member")
	other := dbfx.Runtime(t, "Other name", testutil.Cols{
		"workspace_id": otherWorkspace, "daemon_id": daemon, "provider": "provider1",
	})
	initiate := func(id string, queue bool) int {
		w := httptest.NewRecorder()
		req := newRequest(http.MethodPost, "/api/runtimes/"+id+"/update", map[string]any{"target_version": "v1.0.0", "queue_when_busy": queue})
		if id == other {
			req.Header.Set("X-Workspace-ID", otherWorkspace)
		}
		h.InitiateUpdate(w, withURLParams(req, "runtimeId", id))
		return w.Code
	}
	for _, id := range []string{first, second, other} {
		for _, queue := range []bool{false, true} {
			if code := initiate(id, queue); code != http.StatusForbidden {
				t.Fatalf("managed initiate queue=%t: %d", queue, code)
			}
		}
	}
	if code := initiate(personal, true); code != http.StatusOK {
		t.Fatalf("personal initiate: %d", code)
	}

	// These requests predate registration. A legacy heartbeat starts an
	// immediate update on delivery, while queued daemons wait for approval.
	immediate := mustCreateUpdate(t, h.UpdateStore, first, "old-first", false)
	held := mustCreateUpdate(t, h.UpdateStore, second, "old-second", true)
	if _, err := h.UpdateStore.Transition(ctx, held.ID, scheduleUpdate(nil)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{first, second, personal} {
		want := id == personal
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/heartbeat", map[string]any{"runtime_id": id, "supports_queued_update": id != first})
		w := httptest.NewRecorder()
		h.DaemonHeartbeat(w, req)
		var ack struct {
			Pending *protocol.DaemonHeartbeatPendingUpdate `json:"pending_update"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &ack) != nil || (ack.Pending != nil) != want {
			t.Fatalf("HTTP heartbeat %s: %d %s", id, w.Code, w.Body.String())
		}
		ws := newOwnerDaemonRequest(http.MethodGet, "/api/daemon/ws", nil)
		w = httptest.NewRecorder()
		identity, ok := h.buildDaemonWebSocketIdentity(w, ws, []string{id}, testUserID)
		if !ok {
			t.Fatalf("WS identity: %d %s", w.Code, w.Body.String())
		}
		result, err := h.HandleDaemonWSHeartbeat(ctx, identity, id, protocol.DaemonHeartbeatRequestPayload{RuntimeID: id, SupportsQueuedUpdate: true})
		if err != nil || result == nil || (result.PendingUpdate != nil) != want {
			t.Fatalf("WS heartbeat %s: %+v %v", id, result, err)
		}
	}
	for _, u := range []*UpdateRequest{immediate, held} {
		for _, status := range []string{"scheduled", "running"} {
			w := httptest.NewRecorder()
			req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/runtimes/"+u.RuntimeID+"/update/"+u.ID+"/result", map[string]any{"status": status}, testWorkspaceID, daemon)
			h.ReportUpdateResult(w, withURLParams(req, "runtimeId", u.RuntimeID, "updateId", u.ID))
			if w.Code != http.StatusConflict {
				t.Fatalf("%s report: %d %s", status, w.Code, w.Body.String())
			}
		}
		if pending, err := h.UpdateStore.HasPending(ctx, u.RuntimeID); err != nil || !pending {
			t.Fatalf("managed request started: %v", err)
		}
	}
	if h.allowPendingCLIUpdate(ctx, uuid.NewString()) {
		t.Fatal("missing runtime allowed pending update")
	}
}
