package handler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/teamfiles"
)

func TestTeamPersonalLeaseInterruptsChild(t *testing.T) {
	x := newPersonalFixture(t)
	r, err := testHandler.OpenPersonalRun(t.Context(), x.claim, x.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Renew(x.permit()); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	interrupted := make(chan struct{})
	exit := make(chan struct{})
	result := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		result <- r.WithResources(ctx, func(child context.Context, _ PersonalResources) error {
			close(entered)
			<-child.Done()
			close(interrupted)
			<-exit
			return nil
		})
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatal(err)
	}
	x.id.Revoke(x.claim.Owner, x.claim.Daemon)
	select {
	case <-interrupted:
	case <-time.After(2 * time.Second):
		cancel()
		close(exit)
		<-result
		t.Fatal("revocation did not interrupt the idle child")
	}
	// A freshly registered machine still cannot overlap the stopping child.
	_, blocked := testHandler.OpenPersonalRun(t.Context(), x.claim, x.permit())
	close(exit)
	if err := <-result; !errors.Is(err, teamfiles.ErrDenied) || blocked == nil || !r.closed.Load() {
		t.Fatalf("withdrawal failed: result=%v blocked=%v", err, blocked)
	}
	next, err := testHandler.OpenPersonalRun(t.Context(), x.claim, x.permit())
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}

func TestTeamPersonalPermitCannotReopen(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int64
	}{{"own", 0}, {"reviewed", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			x := personalChatFixture(t, tc.version > 0)
			old := x.permit()
			run, err := testHandler.openPersonalRun(t.Context(), x.claim, old, tc.version)
			if err != nil {
				t.Fatal(err)
			}
			defer run.Close()
			if _, err := testHandler.openPersonalRun(t.Context(), x.claim, old, tc.version); err == nil {
				t.Fatal("opened the same handle twice")
			}
			current := x.permit()
			if err := run.Renew(current); err != nil {
				t.Fatal(err)
			}
			run.Close()
			if _, err := testHandler.openPersonalRun(t.Context(), x.claim, old, tc.version); err == nil {
				t.Fatal("superseded permit reopened task")
			}
			if _, err := testHandler.openPersonalRun(t.Context(), x.claim, current, tc.version); err == nil {
				t.Fatal("released permit reopened task")
			}
			fresh, err := testHandler.openPersonalRun(t.Context(), x.claim, x.permit(), tc.version)
			if err != nil {
				t.Fatal(err)
			}
			fresh.Close()
		})
	}
}
