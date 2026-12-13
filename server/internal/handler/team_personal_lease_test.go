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
