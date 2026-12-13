package teammanaged

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
)

const owner = "ebf34b84-284e-44ba-a94d-c9acae4cd772"

func TestTeamManagedRegistry(t *testing.T) {
	id := util.MustParseUUID(owner)
	daemon := pgtype.Text{String: "worker:1", Valid: true}
	empty, err := Parse("")
	if err != nil || empty.BlocksCLIUpdate(id, daemon) {
		t.Fatal("unconfigured registry blocked an update")
	}
	r, err := Parse(strings.ToUpper(owner) + ":worker:1, " + owner + ":worker2")
	if err != nil {
		t.Fatal(err)
	}
	if !r.BlocksCLIUpdate(id, daemon) || !r.BlocksCLIUpdate(id, pgtype.Text{String: "worker2", Valid: true}) {
		t.Fatal("registered host allowed an update")
	}
	if r.BlocksCLIUpdate(util.MustParseUUID("61356174-98f9-4125-a8df-25f41ca90426"), daemon) ||
		r.BlocksCLIUpdate(id, pgtype.Text{String: "worker:10", Valid: true}) || r.BlocksCLIUpdate(id, pgtype.Text{String: daemon.String}) {
		t.Fatal("unrelated runtime blocked")
	}
}

func TestTeamManagedInvalidConfiguration(t *testing.T) {
	for _, bad := range []string{" ", owner, owner + ":", owner + ": worker", "bad:worker", "00000000-0000-0000-0000-000000000000:worker", owner + ":one\ntwo", owner + ":one,", owner + ":one,secret"} {
		if r, err := Parse(bad); err == nil || r != nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid configuration returned %v, %v", r, err)
		}
	}
}
