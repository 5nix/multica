package teamrepos

import (
	"context"
	"errors"
	"testing"
)

type changingCatalog struct {
	*fixture
	afterSearch func()
}

func (c changingCatalog) Search(ctx context.Context, p Principal, q, cursor string) ([]Repository, string, error) {
	rows, next, err := c.fixture.Search(ctx, p, q, cursor)
	c.afterSearch()
	return rows, next, err
}

func TestGrantChangeRejectsInFlightResults(t *testing.T) {
	f := setup()
	ctx, scope := t.Context(), f.install.Scope
	p := Principal{Scope: scope, User: f.actor.User}
	disconnect := func() {
		t.Helper()
		want(t, f.ChangeGrant(p, func() error {
			if _, _, err := f.Settings(ctx, scope); !errors.Is(err, ErrDenied) {
				t.Error("served during disconnection")
			}
			return ErrUnavailable
		}), ErrUnavailable)
	}
	token, err := f.Begin(ctx, scope, 0, Select, []int64{2})
	want(t, err, nil)
	f.onRead = disconnect
	want(t, f.Finish(ctx, scope, token, true), ErrStale)
	f.verify(t, 0, false)
	f.onRead = nil
	f.Service.github = changingCatalog{f, disconnect}
	if rows, next, err := f.Service.Search(ctx, scope, "sample", "cursor"); !errors.Is(err, ErrDenied) || len(rows) > 0 || next != "" {
		t.Fatal("returned results for previous authorization")
	}
	f.Service.github = f
	f.change(t, 0, Select, 2)
	f.onRead = disconnect
	want(t, f.CheckRead(ctx, f.binding.Claim, 2), ErrDenied)
}

func TestGrantChangePreservesOtherSessionsAndPolicy(t *testing.T) {
	f := setup()
	ctx, scope := t.Context(), f.install.Scope
	f.change(t, 0, Select, 2)
	token, err := f.Begin(ctx, scope, 1, Select, []int64{3})
	want(t, err, nil)
	p := Principal{Scope: scope, User: "peer"}
	want(t, f.ChangeGrant(p, func() error { return nil }), nil)
	want(t, f.Finish(ctx, scope, token, true), nil)
	f.verify(t, 2, false, 3)
}

func TestGrantChangeBeforeWriteReservation(t *testing.T) {
	f := setup()
	f.change(t, 0, Select, 2)
	f.binding.Operation = Push
	f.binding.EffectID = "action"
	permit, err := f.authorize(t.Context(), f.binding.Claim, 2, Push)
	want(t, err, nil)
	want(t, f.ChangeGrant(permit.principal, func() error { return nil }), nil)
	want(t, f.reserve(effectKey("w", "task", "action"), permit), ErrDenied)
	want(t, f.Service.Write(t.Context(), f.binding.Claim, 2, Push), nil)
}
