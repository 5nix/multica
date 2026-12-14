package handler

import "testing"

func TestTeamTemplateAuthorityInterruption(t *testing.T) {
	for _, kind := range []string{"reviewer", "runtime", "skill", "candidate list", "invocation"} {
		t.Run(kind, func(t *testing.T) {
			f := newFallbackChat(t, false)
			enableTemplateReview(t, f)
			if kind == "runtime" {
				dbfx.Exec(t, "UPDATE agent_runtime SET owner_id=$2,visibility='public' WHERE id=$1", f.backup.RuntimeID, f.member.UserID)
			}
			approveTemplate(t, f)
			switch kind {
			case "reviewer":
				var role string
				dbfx.QueryRow(t, "SELECT role FROM member WHERE user_id=$1 AND workspace_id=$2", testUserID, testWorkspaceID).Scan(&role)
				dbfx.Exec(t, "UPDATE member SET role='member' WHERE user_id=$1 AND workspace_id=$2", testUserID, testWorkspaceID)
				dbfx.Exec(t, "UPDATE member SET role=$3 WHERE user_id=$1 AND workspace_id=$2", testUserID, testWorkspaceID, role)
			case "runtime":
				dbfx.Exec(t, "UPDATE agent_runtime SET visibility='private' WHERE id=$1", f.backup.RuntimeID)
				dbfx.Exec(t, "UPDATE agent_runtime SET visibility='public' WHERE id=$1", f.backup.RuntimeID)
			case "skill":
				skill := createVersionTestSkill(t, "Review "+f.agent, nil)
				dbfx.Exec(t, "INSERT INTO agent_skill(agent_id,skill_id) VALUES($1,$2)", f.agent, skill.ID)
				dbfx.Exec(t, "DELETE FROM agent_skill WHERE agent_id=$1", f.agent)
			case "candidate list":
				dbfx.Exec(t, "UPDATE team_agent_fallback SET version=version+1 WHERE agent_id=$1", f.agent)
				dbfx.Exec(t, "UPDATE team_agent_fallback SET version=1 WHERE agent_id=$1", f.agent)
			case "invocation":
				dbfx.Exec(t, "DELETE FROM agent_invocation_target WHERE agent_id=$1", f.agent)
				dbfx.Exec(t, "INSERT INTO agent_invocation_target(agent_id,target_type,target_id) VALUES ($1,'workspace',$2)", f.agent, testWorkspaceID)
			}
			s := templateAPI(t, f, testUserID, nil, 200)
			if s.Approved || !s.Eligible || s.Version <= 1 {
				t.Fatal("prior approval survived a change of authority", s.Version, s.Approved, s.Eligible)
			}
			approveTemplate(t, f)
		})
	}
}

func TestTeamTemplateCosmeticEdit(t *testing.T) {
	f := newFallbackChat(t, false)
	enableTemplateReview(t, f)
	approveTemplate(t, f)
	dbfx.Exec(t, "UPDATE agent SET name='Renamed',instructions=COALESCE(NULL,instructions),runtime_id=runtime_id,updated_at=now() WHERE id=$1", f.agent)
	if s := templateAPI(t, f, testUserID, nil, 200); !s.Approved || s.Version != 1 {
		t.Fatal("cosmetic edit invalidated review")
	}
}

func TestTeamTemplateHeartbeat(t *testing.T) {
	x := personalChatFixture(t, true)
	ctx := t.Context()
	run, err := testHandler.OpenReviewedPersonalRun(ctx, x.claim, x.permit(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "UPDATE agent_runtime SET last_seen_at=now() WHERE id=$1", x.claim.Runtime); err != nil {
		t.Fatal(err)
	}
	if _, err = run.ReviewedTemplate(ctx); err != nil {
		t.Fatal("heartbeat interrupted review", err)
	}
}
