package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/pkg/featureflag"
)

func enableTemplateReview(t *testing.T, f fallbackChatFixture) {
	t.Helper()
	withFeatureFlag(t, testHandler, featureflags.TeamTemplates, true)
	p := featureflag.NewStaticProvider()
	for _, k := range []string{featureflags.TeamFiles, featureflags.TeamRepos, featureflags.TeamTemplates} {
		p.Set(k, featureflag.Rule{Default: true})
	}
	testHandler.FeatureFlags = featureflag.NewService(p)
	testHandler.TaskService.FeatureFlags = testHandler.FeatureFlags
	dbfx.Exec(t, "UPDATE agent SET instructions='Summarize selected input' WHERE id=$1", f.agent)
	dbfx.Cleanup(t, "DELETE FROM team_template_review WHERE agent_id=$1", f.agent)
}

func templateAPI(t *testing.T, f fallbackChatFixture, user string, body any, want int) templateSnapshot {
	t.Helper()
	req := withURLParam(teamRepoRequestAs(t, user, "", "", body), "agentId", f.agent)
	w := httptest.NewRecorder()
	testHandler.TeamTemplate(w, req)
	if w.Code != want || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("review response %d want %d: %s", w.Code, want, w.Body.String())
	}
	var out templateSnapshot
	if want == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func approveTemplate(t *testing.T, f fallbackChatFixture) map[string]any {
	t.Helper()
	s := templateAPI(t, f, testUserID, nil, 200)
	if !s.Eligible || len(s.Rows) != 2 || s.Rows[0].RuntimeID != f.primary.RuntimeID || s.Fingerprint == "" || s.Instructions != "Summarize selected input" {
		t.Fatalf("snapshot %+v", s)
	}
	body := map[string]any{"approved": true, "version": s.Version, "expected_user_id": testUserID, "fingerprint": s.Fingerprint}
	templateAPI(t, f, testUserID, body, 204)
	return body
}

func TestTeamTemplateReview(t *testing.T) {
	f := newFallbackChat(t, false)
	templateAPI(t, f, testUserID, nil, 404)
	enableTemplateReview(t, f)
	templateAPI(t, f, uuidToString(f.member.UserID), nil, 403)
	old := approveTemplate(t, f)
	s := templateAPI(t, f, testUserID, nil, 200)
	if s.Version != 1 || !s.Approved {
		t.Fatal(s)
	}
	templateAPI(t, f, testUserID, old, 409)
	dbfx.Exec(t, "UPDATE agent SET instructions='Unreviewed instructions' WHERE id=$1", f.agent)
	s = templateAPI(t, f, testUserID, nil, 200)
	if s.Approved || !s.Eligible || s.Fingerprint == old["fingerprint"] {
		t.Fatal(s)
	}
	if s.Version != 2 {
		t.Fatal("edit did not advance version")
	}
	old["version"] = s.Version
	templateAPI(t, f, testUserID, old, 409)
	dbfx.Exec(t, "UPDATE agent SET instructions='Summarize selected input' WHERE id=$1", f.agent)
	if restored := templateAPI(t, f, testUserID, nil, 200); restored.Approved {
		t.Fatal("undo restored a withdrawn review")
	}
	dbfx.Exec(t, `UPDATE agent SET custom_env='{"private":"value"}' WHERE id=$1`, f.agent)
	s = templateAPI(t, f, testUserID, nil, 200)
	if s.Approved || s.Eligible || s.Fingerprint != "" || len(s.Rows) != 0 || s.Instructions != "" {
		t.Fatal(s)
	}
	withdrawal := map[string]any{"approved": false, "version": s.Version, "expected_user_id": uuidToString(f.member.UserID)}
	templateAPI(t, f, testUserID, withdrawal, 403)
	withdrawal["expected_user_id"] = testUserID
	templateAPI(t, f, testUserID, withdrawal, 204)
	templateAPI(t, f, testUserID, withdrawal, 409)
	if s := templateAPI(t, f, testUserID, nil, 200); s.Version != 3 || s.Approved {
		t.Fatal(s)
	}
}

func TestTeamTemplatePrivateCandidate(t *testing.T) {
	f := newFallbackChat(t, false)
	enableTemplateReview(t, f)
	approveTemplate(t, f)
	dbfx.Exec(t, "UPDATE agent_runtime SET owner_id=$2,visibility='private',shared_with='{}' WHERE id=$1", f.backup.RuntimeID, f.member.UserID)
	if s := templateAPI(t, f, testUserID, nil, 200); s.Approved || s.Eligible || s.Rows != nil || s.Instructions != "" || s.Fingerprint != "" {
		t.Fatal(s)
	}
}

func TestTeamTemplateConcurrentReview(t *testing.T) {
	f := newFallbackChat(t, false)
	enableTemplateReview(t, f)
	approveTemplate(t, f)
	s := templateAPI(t, f, testUserID, nil, 200)
	results := make(chan int, 2)
	ready := make(chan struct{})
	for _, approve := range []bool{true, false} {
		body := map[string]any{"approved": approve, "version": s.Version, "expected_user_id": testUserID}
		if approve {
			body["fingerprint"] = s.Fingerprint
		}
		req := withURLParam(teamRepoRequestAs(t, testUserID, "", "", body), "agentId", f.agent)
		go func() {
			<-ready
			w := httptest.NewRecorder()
			testHandler.TeamTemplate(w, req)
			results <- w.Code
		}()
	}
	close(ready)
	seen := map[int]int{}
	for range 2 {
		seen[<-results]++
	}
	if seen[204] != 1 || seen[409] != 1 || templateAPI(t, f, testUserID, nil, 200).Version != 2 {
		t.Fatalf("concurrent review %v", seen)
	}
}
