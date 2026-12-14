package handler

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func requireNativeControlDenied(t *testing.T, x *personalFixture, version int64) {
	t.Helper()
	// A competing controller has its own live context and a fresh proof.
	entered := false
	err := testHandler.ControlPersonalRun(t.Context(), x.claim, version, x.prove, func(context.Context, *PersonalSession) error {
		entered = true
		return nil
	})
	if entered || err == nil {
		t.Fatalf("unexpected admission: entered=%v err=%v", entered, err)
	}
}

func TestTeamControllerNativeSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int64
	}{{"own", 0}, {"reviewed", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			x := personalChatFixture(t, tc.version > 0)
			var saved *PersonalSession
			var read bool
			err := testHandler.ControlPersonalRun(t.Context(), x.claim, tc.version, x.prove, func(ctx context.Context, s *PersonalSession) error {
				saved = s
				requireNativeControlDenied(t, x, tc.version)
				if tc.version > 0 {
					snapshot, err := s.ReviewedTemplate()
					owner := uuidToString(x.chat.member.UserID)
					if err != nil || snapshot.Owner != owner || snapshot.Source != x.chat.agent ||
						snapshot.Instance != templateInstance(x.claim.Workspace, owner, x.chat.agent) ||
						snapshot.Version != tc.version || snapshot.Instructions != "Summarize selected input" || snapshot.Candidate != x.chat.primary {
						t.Fatalf("unexpected reviewed template: %+v err=%v", snapshot, err)
					}
				}
				return s.WithResources(func(child context.Context, resources PersonalResources) error {
					read = true
					if err := ctx.Err(); err != nil {
						return err
					}
					return resources.CheckAccess(child)
				})
			})
			if err != nil || saved == nil || !read {
				t.Fatalf("session did not complete: read=%v err=%v", read, err)
			}
			if _, err := saved.ReviewedTemplate(); err == nil {
				t.Fatal("returned session exposed a template")
			}
			read = false
			err = saved.WithResources(func(context.Context, PersonalResources) error {
				read = true
				return nil
			})
			if read || err == nil {
				t.Fatal("returned session admitted a resource reader")
			}
		})
	}
}

func TestTeamControllerNativeIdleCancellation(t *testing.T) {
	for _, cause := range []string{"permit revoked", "chat archived"} {
		t.Run(cause, func(t *testing.T) {
			x := personalChatFixture(t, false)
			interrupted := false
			err := testHandler.ControlPersonalRun(t.Context(), x.claim, 0, x.prove, func(ctx context.Context, _ *PersonalSession) error {
				if err := ctx.Err(); err != nil {
					t.Fatalf("controller already canceled: %v", err)
				}
				if cause == "permit revoked" {
					x.id.Revoke(x.claim.Owner, x.claim.Daemon)
				} else {
					dbfx.Exec(t, "UPDATE chat_session SET status='archived' WHERE id=$1", x.chat.session)
				}
				// No resource access should be necessary to observe withdrawal.
				select {
				case <-ctx.Done():
					interrupted = true
				case <-time.After(10 * time.Second):
					t.Fatal("idle controller did not observe withdrawal")
				}
				if cause == "permit revoked" {
					requireNativeControlDenied(t, x, 0)
				}
				// Even a successful callback must not authorize publication.
				return nil
			})
			if !interrupted || err == nil {
				t.Fatalf("withdrawal failed: interrupted=%v err=%v", interrupted, err)
			}
		})
	}
}

func TestTeamControllerNativeAdmission(t *testing.T) {
	t.Run("stale dispatch", func(t *testing.T) {
		x := personalChatFixture(t, false)
		// Keep the signed claim intact while advancing the database generation.
		dbfx.Exec(t, "UPDATE agent_task_queue SET dispatched_at=dispatched_at+interval '1 second' WHERE id=$1", x.claim.Task)
		requireNativeControlDenied(t, x, 0)
	})
	t.Run("shared without review", func(t *testing.T) {
		x := personalChatFixture(t, true)
		requireNativeControlDenied(t, x, 0)
		requireNativeControlDenied(t, x, 2)
		templateAPI(t, x.chat, testUserID, map[string]any{"approved": false, "expected_user_id": testUserID, "version": 1}, http.StatusNoContent)
		requireNativeControlDenied(t, x, 1)
	})
}

func TestTeamControllerAcrossInstances(t *testing.T) {
	x := personalChatFixture(t, false)
	h := testHandler
	other := &Handler{Queries: h.Queries, DB: h.DB, TxStarter: h.TxStarter, TeamManaged: h.TeamManaged, TaskService: h.TaskService}
	if err := other.ConfigurePersonalRuns(x.id); err != nil {
		t.Fatal(err)
	}
	try := func() bool {
		entered := false
		err := other.ControlPersonalRun(t.Context(), x.claim, 0, x.prove, func(context.Context, *PersonalSession) error { entered = true; return nil })
		if entered != (err == nil) {
			t.Fatalf("inconsistent admission: %v %v", entered, err)
		}
		return entered
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := h.ControlPersonalRun(ctx, x.claim, 0, x.prove, func(context.Context, *PersonalSession) error {
		if try() {
			t.Error("second instance admitted while first was active")
		}
		cancel()
		if try() {
			t.Error("second instance admitted before canceled controller returned")
		}
		return nil
	})
	if err == nil {
		t.Fatal("canceled controller returned success")
	}
	if !try() {
		t.Fatal("second instance could not acquire after confirmed exit")
	}
}

func TestTeamControllerReservation(t *testing.T) {
	for _, scenario := range []string{"interrupted callback", "replaced reservation"} {
		t.Run(scenario, func(t *testing.T) {
			x := personalChatFixture(t, false)
			ws, task := x.claim.Workspace, x.claim.Task
			const condition = "workspace_id=$1 AND resource_id=$2 AND kind='controller' AND subject_id=$2"
			t.Cleanup(func() { dbfx.Exec(t, "DELETE FROM team_personal_watch WHERE "+condition, ws, task) })
			invoke := func() error {
				return testHandler.ControlPersonalRun(t.Context(), x.claim, 0, x.prove, func(ctx context.Context, s *PersonalSession) error {
					if scenario == "interrupted callback" {
						panic("interrupted")
					}
					dbfx.Exec(t, "UPDATE team_personal_watch SET stamp=gen_random_uuid() WHERE "+condition, ws, task)
					if s.WithResources(func(context.Context, PersonalResources) error { return nil }) == nil {
						t.Fatal("replaced reservation allowed access")
					}
					return nil
				})
			}
			if scenario == "interrupted callback" {
				func() {
					defer func() {
						if recover() != "interrupted" {
							t.Fatal("missing interruption")
						}
					}()
					_ = invoke()
				}()
			} else if invoke() == nil {
				t.Fatal("stale controller published")
			}
			requireNativeControlDenied(t, x, 0)
			var count int
			if err := testHandler.DB.QueryRow(t.Context(), "SELECT count(*) FROM team_personal_watch WHERE "+condition, ws, task).Scan(&count); err != nil || count != 1 {
				t.Fatalf("lost reservation: %d %v", count, err)
			}
		})
	}
}
