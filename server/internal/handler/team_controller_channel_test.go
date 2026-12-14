package handler

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/teamfiles"
	"github.com/multica-ai/multica/server/internal/teammanaged"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestTeamControllerChannel(t *testing.T) {
	for _, tc := range []string{"own", "reviewed", "wrong witness", "wrong review", "stale", "withdraw", "lost", "abort", "shutdown"} {
		t.Run(tc, func(t *testing.T) {
			f := personalChatFixture(t, tc == "reviewed")
			h := testHandler
			h.personalRuns = nil
			c := f.claim
			mp, mk, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			ip, ik, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			serve, err := h.NewPersonalController("test", []teammanaged.Enrollment{{Workspace: c.Workspace, Runtime: c.Runtime, Owner: c.Owner, Provider: c.Provider, Daemon: c.Daemon, Machine: mp, Isolation: ip}})
			if err != nil {
				t.Fatal(err)
			}
			user := uuidToString(f.chat.member.UserID)
			parent, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			file, err := h.TeamFiles.Upload(context.WithValue(parent, teamFileUserKey{}, user), c.Workspace, teamfiles.Scope{Kind: teamfiles.Personal}, "sample.txt", []byte("private fixture data"))
			if err != nil {
				t.Fatal(err)
			}
			set := func(selected bool) {
				t.Helper()
				path := "/api/team/v1/files/" + file.ID + "/tasks"
				get := withURLParam(newRequestAs(user, http.MethodGet, path, nil), "fileId", file.ID)
				addFileTaskSession(t, get, user)
				var resp struct{ Tasks []fileTaskOption }
				testutil.Call(t, h.TeamFileTasks, get).Want(200).JSON(&resp)
				if len(resp.Tasks) != 1 || resp.Tasks[0].ID != c.Task || resp.Tasks[0].Selected == selected {
					t.Fatal("wrong task grant")
				}
				put := withURLParam(newRequestAs(user, http.MethodPut, path+"/"+c.Task, map[string]any{"expected_user_id": user, "selected": selected, "version": resp.Tasks[0].Version}), "fileId", file.ID)
				addFileTaskSession(t, put, user)
				chi.RouteContext(put.Context()).URLParams.Add("taskId", c.Task)
				testutil.Call(t, h.TeamFileTasks, put).Want(204)
			}
			version := int64(0)
			if tc == "reviewed" {
				version = 1
			}
			if tc == "stale" {
				c.Generation++
			}
			sign := func(k ed25519.PrivateKey, env string) teammanaged.Prover {
				return func(ctx context.Context, claim teammanaged.Claim, n [32]byte) ([]byte, error) {
					if c != claim {
						return nil, errors.New("wrong assignment")
					}
					return teammanaged.SignChallenge(k, env, c, n)
				}
			}
			if tc == "wrong witness" {
				ik = mk
			}
			witness := teammanaged.WitnessEnvironment("test", version)
			if tc == "wrong review" {
				witness = teammanaged.WitnessEnvironment("test", 1)
			}
			a, b := net.Pipe()
			server := make(chan error, 1)
			srv, shutdown := context.WithCancel(parent)
			defer shutdown()
			go func() { server <- serve(srv, a) }()
			defer func() { cancel(); _ = b.Close() }()
			entered := false
			err = teammanaged.RunController(parent, b, c, version, sign(mk, "test"), sign(ik, witness), func(ctx context.Context, client *teammanaged.ControllerClient) error {
				entered = true
				if snapshot, snapshotErr := client.ReviewedTemplate(ctx); version == 0 {
					if snapshotErr == nil {
						t.Fatal("personal run exposed template")
					}
				} else if snapshotErr != nil || snapshot.Candidate != f.chat.primary || snapshot.Version != version ||
					snapshot.Instance != templateInstance(c.Workspace, user, f.chat.agent) || snapshot.Instructions != "Summarize selected input" {
					t.Fatalf("invalid review snapshot: %v", snapshotErr)
				}
				if tc == "shutdown" {
					shutdown()
					<-ctx.Done()
					return nil
				}
				if tc == "lost" {
					b.Close()
					return teamfiles.ErrDenied
				}
				if tc == "abort" {
					return teamfiles.ErrDenied
				}
				if _, err := client.ReadFile(ctx, file.ID); err == nil {
					t.Fatal("unselected input")
				}
				set(true)
				got, err := client.ReadFile(ctx, file.ID)
				if err != nil || string(got) != "private fixture data" {
					t.Fatalf("selected read: %v", err)
				}
				if tc == "withdraw" {
					set(false)
				}
				return nil
			})
			result := <-server
			want := tc == "own" || tc == "reviewed"
			if entered != (want || tc == "lost" || tc == "abort" || tc == "withdraw" || tc == "shutdown") || (result == nil) != want || (err == nil) != want {
				t.Fatalf("entered=%t client=%v server=%v", entered, err, result)
			}
			if (tc == "shutdown" || tc == "withdraw" || tc == "abort") && !errors.Is(err, teammanaged.ErrControllerRefused) {
				t.Fatalf("missing refusal receipt: %v", err)
			}
			var retained bool
			if err := testPool.QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM team_personal_watch WHERE workspace_id=$1 AND resource_id=$2 AND kind='controller')", c.Workspace, c.Task).Scan(&retained); err != nil {
				t.Fatal(err)
			}
			if retained {
				dbfx.Exec(t, "DELETE FROM team_personal_watch WHERE workspace_id=$1 AND resource_id=$2 AND kind='controller'", c.Workspace, c.Task)
			}
			if retained != (tc == "lost") {
				t.Fatalf("retained=%v", retained)
			}
		})
	}
}
