package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestProjectAccessRefresh(t *testing.T) {
	f := newPrivateProjectFixture(t)
	h := *testHandler
	h.Bus = events.New()
	var changes []events.Event
	for _, kind := range []string{"project:access_changed", "autopilot:access_changed"} {
		h.Bus.Subscribe(kind, func(e events.Event) { changes = append(changes, e) })
	}
	expect := func(recipient string) {
		t.Helper()
		defer func() { changes = nil }()
		if recipient == "" {
			if len(changes) != 0 {
				t.Fatalf("unexpected refresh for unchanged access: %d", len(changes))
			}
			return
		}
		if len(changes) != 2 || changes[0].Type != "project:access_changed" || changes[1].Type != "autopilot:access_changed" {
			t.Fatalf("got %d access refreshes, want one per domain", len(changes))
		}
		for _, e := range changes {
			b, err := json.Marshal(e.Payload)
			if err != nil || string(b) != "{}" || e.ActorID != "" || e.ActorType != "system" || e.WorkspaceID != testWorkspaceID || e.MemberPrivateUserID != recipient {
				t.Fatalf("want an empty member-scoped refresh, got %+v", e)
			}
		}
	}
	path := "/api/projects/" + f.projectID
	remove := func(actor string) *testutil.Response {
		req := testutil.WithURLParams(asUser(newRequest(http.MethodDelete, path+"/members/"+f.insider, nil), actor), "id", f.projectID, "userId", f.insider)
		return testutil.Call(t, h.RemoveProjectMember, req)
	}
	add := func(ids ...string) *testutil.Response {
		req := withURLParam(asUser(newRequest(http.MethodPost, path+"/members", map[string]any{"user_ids": ids}), testUserID), "id", f.projectID)
		return testutil.Call(t, h.AddProjectMembers, req)
	}
	remove(f.insider).Want(http.StatusForbidden)
	expect("")
	remove(testUserID).Want(http.StatusNoContent)
	expect(f.insider)
	remove(testUserID).Want(http.StatusNotFound)
	expect("")
	add(f.insider, "00000000-0000-0000-0000-00000000beef").Want(http.StatusBadRequest)
	expect("")
	add(testUserID, f.insider).Want(http.StatusOK)
	expect(f.insider)
	add(f.insider).Want(http.StatusOK)
	expect("")
	dbfx.Cleanup(t, "DELETE FROM project_member WHERE project_id=$1 AND user_id=$2", f.projectID, f.outsider)
	req := withURLParam(asUser(newRequest(http.MethodPut, path, map[string]any{"member_ids": []string{f.insider, f.outsider}}), testUserID), "id", f.projectID)
	testutil.Call(t, h.UpdateProject, req).Want(http.StatusOK)
	expect(f.outsider)
}

func TestProjectVisibilityRefresh(t *testing.T) {
	f := newPrivateProjectFixture(t)
	h := *testHandler
	h.Bus = events.New()
	var changes []events.Event
	h.Bus.Subscribe("autopilot:project_visibility_changed", func(e events.Event) { changes = append(changes, e) })
	update := func(visibility string) {
		t.Helper()
		req := withURLParam(asUser(newRequest(http.MethodPut, "/api/projects/"+f.projectID, map[string]string{"visibility": visibility}), testUserID), "id", f.projectID)
		testutil.Call(t, h.UpdateProject, req).Want(http.StatusOK)
	}
	for _, visibility := range []string{"workspace", "private"} {
		changes = nil
		update(visibility)
		update(visibility)
		if len(changes) != 1 {
			t.Fatalf("switch to %s: got %d refreshes", visibility, len(changes))
		}
		event := changes[0]
		b, err := json.Marshal(event.Payload)
		if err != nil || string(b) != "{}" || event.ActorID != "" || event.ActorType != "system" || event.WorkspaceID != testWorkspaceID || event.MemberPrivateUserID != "" {
			t.Fatal("visibility refresh must be anonymous and workspace-scoped")
		}
	}
}
