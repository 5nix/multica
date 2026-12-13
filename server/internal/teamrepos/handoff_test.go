package teamrepos

import (
	"context"
	"path/filepath"
	"testing"
)

// Native retries have new task IDs even though an external effect still
// belongs to the original request.
func TestEffectFollowsRootAcrossNativeRetry(t *testing.T) {
	for _, op := range []Operation{Push, CreatePR} {
		t.Run(string(op), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "private")
			f := openWriter(t, dir)
			f.change(t, 0, Select, 2)
			f.binding.Operation = op
			want(t, dispatch(t, f), nil)
			f.binding.EffectID = "ambiguous"
			f.writeErr = context.DeadlineExceeded
			want(t, dispatch(t, f), ErrUncertain)
			want(t, f.Close(), nil)
			f = openWriter(t, dir)
			f.binding.Operation = op
			f.binding.Task = "retry-child"
			f.binding.Generation++
			f.binding.Runtime = "other"
			want(t, dispatch(t, f), ErrDuplicate)
			f.binding.EffectID = "ambiguous"
			want(t, dispatch(t, f), ErrUncertain)
			if f.writes.Load() != 0 {
				t.Fatal("replayed a previous attempt")
			}
		})
	}
}

type revokeAtDispatch struct{ *fixture }

func (r revokeAtDispatch) Resolve(ctx context.Context, c Claim, op Operation) (Binding, error) {
	r.mu.Lock()
	reserved := len(r.Service.writes) > 0
	r.mu.Unlock()
	if reserved {
		return Binding{}, ErrDenied
	}
	return r.fixture.Resolve(ctx, c, op)
}

func TestEffectRechecksAfterReservation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	f := openWriter(t, dir)
	f.change(t, 0, Select, 2)
	f.identity = revokeAtDispatch{f}
	want(t, dispatch(t, f), ErrDenied)
	if f.writes.Load() != 0 {
		t.Fatal("sent operation after permission loss")
	}
	want(t, f.Close(), nil)
	f = openWriter(t, dir)
	want(t, dispatch(t, f), nil)
	if f.writes.Load() != 1 {
		t.Fatal("never-dispatched operation remained blocked")
	}
}

func TestEffectRejectsUnverifiedRoot(t *testing.T) {
	f := openWriter(t, filepath.Join(t.TempDir(), "private"))
	f.change(t, 0, Select, 2)
	f.binding.RootTaskID = ""
	want(t, dispatch(t, f), ErrDenied)
	if f.writes.Load() != 0 || len(f.Service.writes) != 0 {
		t.Fatal("reserved or sent a write without a verified root")
	}
}
