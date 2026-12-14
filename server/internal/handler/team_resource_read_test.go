package handler

import (
	"context"
	"testing"
)

func TestTeamPersonalResourceAdmission(t *testing.T) {
	x := newPersonalFixture(t)
	ctx := t.Context()
	run, err := testHandler.OpenPersonalRun(ctx, x.claim, x.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	var retained PersonalResources
	err = run.WithResources(ctx, func(child context.Context, access PersonalResources) error {
		retained = access
		if access.CheckAccess(child) != nil {
			t.Fatal("active reader denied")
		}
		if run.WithResources(ctx, func(context.Context, PersonalResources) error {
			t.Fatal("duplicate admission")
			return nil
		}) == nil {
			t.Fatal("overlap accepted")
		}
		run.Close()
		if child.Err() == nil {
			t.Fatal("worker not cancelled")
		}
		if _, err := testHandler.OpenPersonalRun(ctx, x.claim, x.permit()); err == nil {
			t.Fatal("premature readmission")
		}
		return nil
	})
	if err == nil || retained == nil || retained.CheckAccess(ctx) == nil {
		t.Fatal("stale success or retained authority")
	}
	next, err := testHandler.OpenPersonalRun(ctx, x.claim, x.permit())
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err = next.WithResources(ctx, func(child context.Context, access PersonalResources) error {
		retained = access
		return access.CheckAccess(child)
	}); err != nil || retained.CheckAccess(ctx) == nil {
		t.Fatal("incorrect readmission or leaked callback", err)
	}
}
