package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type controllerFault struct {
	db.DBTX
	fault    string
	injected bool
	cancel   context.CancelFunc
	late     pgx.Tx
}

type interruptedStamp struct {
	pgx.Row
	fault *controllerFault
}

func (r interruptedStamp) Scan(_ ...any) error {
	var stamp pgtype.UUID
	if err := r.Row.Scan(&stamp); err != nil {
		return err
	}
	r.fault.injected = true
	r.fault.cancel()
	return context.Canceled
}

type controllerFaultTx struct {
	pgx.Tx
	f *controllerFault
}

func (f *controllerFault) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := testPool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &controllerFaultTx{Tx: tx, f: f}, nil
}

func (tx *controllerFaultTx) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return tx.f.query(tx.Tx, ctx, query, args...)
}

func (tx *controllerFaultTx) Commit(ctx context.Context) error {
	err := tx.Tx.Commit(ctx)
	if err == nil && !tx.f.injected && tx.f.fault == "lost commit reply" {
		tx.f.injected = true
		tx.f.cancel()
		return context.Canceled
	}
	return err
}

func (f *controllerFault) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	// Delay the visibility of an autocommit statement until compensation
	// has already returned. An explicit transaction controls its own commit.
	if !f.injected && f.late != nil && strings.Contains(query, "-- name: ReservePersonalController") {
		return f.query(f.late, ctx, query, args...)
	}
	return f.query(f.DBTX, ctx, query, args...)
}

func (f *controllerFault) query(conn db.DBTX, ctx context.Context, query string, args ...any) pgx.Row {
	if !f.injected && strings.Contains(query, "-- name: ReservePersonalController") {
		switch f.fault {
		case "lost acknowledgement", "late insert":
			return interruptedStamp{conn.QueryRow(ctx, query, args...), f}
		case "admission contention":
			f.injected = true
			return busyAdmission{}
		}
	}
	return conn.QueryRow(ctx, query, args...)
}

type busyAdmission struct{}

func (busyAdmission) Scan(...any) error { return &pgconn.PgError{Code: "55P03"} }
func (f *controllerFault) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	if !f.injected && f.fault == "transient cleanup" && strings.Contains(query, "-- name: ReleasePersonalController") {
		f.injected = true
		return pgconn.CommandTag{}, errors.New("interrupted before delete")
	}
	return f.DBTX.Exec(ctx, query, args...)
}

func TestTeamControllerReservationFault(t *testing.T) {
	for _, fault := range []string{"lost acknowledgement", "late insert", "lost commit reply", "admission contention", "transient cleanup"} {
		t.Run(fault, func(t *testing.T) {
			x := newPersonalFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &controllerFault{DBTX: testPool, fault: fault, cancel: cancel}
			h := testHandler
			if fault == "late insert" {
				late, err := testPool.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer late.Rollback(t.Context())
				f.late = late
			}
			saved, starter := h.Queries, h.TxStarter
			h.TxStarter = f
			h.Queries = db.New(f)
			defer func() { h.Queries, h.TxStarter = saved, starter }()
			t.Cleanup(func() {
				dbfx.Exec(t, "DELETE FROM team_personal_watch WHERE resource_id=$1 AND kind='controller'", x.claim.Task)
			})
			calls := 0
			use := func(context.Context, *PersonalSession) error { calls++; return nil }
			err := h.ControlPersonalRun(ctx, x.claim, 0, x.prove, use)
			want := 1
			if f.late != nil {
				if err := f.late.Commit(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if fault == "lost acknowledgement" || fault == "late insert" || fault == "lost commit reply" {
				want = 0
			}
			if !f.injected || calls != want || (err == nil) != (want == 1) {
				t.Errorf("first call fault=%v calls=%d err=%v", f.injected, calls, err)
			}
			if err := h.ControlPersonalRun(t.Context(), x.claim, 0, x.prove, use); err != nil || calls != want+1 {
				t.Fatalf("admission not recovered: calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestTeamControllerResultConsent(t *testing.T) {
	for _, change := range []string{"unchanged", "withdraw", "regrant", "delete", "ignored after read", "ignored withdrawal"} {
		t.Run(change, func(t *testing.T) {
			x := newPersonalFixture(t)
			h := testHandler
			ctx := context.WithValue(t.Context(), teamFileUserKey{}, testUserID)
			file, err := h.TeamFiles.Upload(ctx, testWorkspaceID, teamfiles.Scope{Kind: teamfiles.Personal}, "input.txt", []byte("input"))
			if err != nil {
				t.Fatal(err)
			}
			path := "/api/team/v1/files/" + file.ID + "/tasks"
			set := func(selected bool) {
				t.Helper()
				get := withURLParam(newRequest(http.MethodGet, path, nil), "fileId", file.ID)
				addFileTaskSession(t, get, testUserID)
				var resp struct{ Tasks []fileTaskOption }
				testutil.Call(t, h.TeamFileTasks, get).Want(200).JSON(&resp)
				if len(resp.Tasks) != 1 || resp.Tasks[0].Selected == selected {
					t.Fatal("wrong selection state")
				}
				put := withURLParam(newRequest(http.MethodPut, path+"/"+x.claim.Task, map[string]any{"expected_user_id": testUserID, "selected": selected, "version": resp.Tasks[0].Version}), "fileId", file.ID)
				addFileTaskSession(t, put, testUserID)
				chi.RouteContext(put.Context()).URLParams.Add("taskId", x.claim.Task)
				testutil.Call(t, h.TeamFileTasks, put).Want(204)
			}
			read := false
			err = h.ControlPersonalRun(ctx, x.claim, 0, x.prove, func(_ context.Context, s *PersonalSession) error {
				set(true)
				if err := s.WithResources(func(child context.Context, a PersonalResources) error {
					b, err := a.ReadFile(child, file.ID)
					read = string(b) == "input"
					switch change {
					case "ignored after read":
						return errors.New("child exited after consuming input")
					case "ignored withdrawal":
						set(false)
					}
					return err
				}); err != nil {
					if strings.HasPrefix(change, "ignored ") {
						return nil
					}
					t.Fatal(err)
				}
				switch change {
				case "withdraw":
					set(false)
				case "regrant":
					set(false)
					set(true)
				case "delete":
					if err := h.TeamFiles.Delete(ctx, testWorkspaceID, file.ID); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			})
			if !read || (err == nil) != (change == "unchanged") {
				t.Fatalf("read=%v completion=%v", read, err)
			}
		})
	}
}
