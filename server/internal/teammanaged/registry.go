// Package teammanaged protects deployment-managed CLI installations from updates.
// A daemon ID is self-reported. Matching a registration never proves possession
// of a machine credential or permission to execute a task.
package teammanaged

import (
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
)

// One owner's daemon shares its binary across providers and workspaces.
type host struct {
	owner  pgtype.UUID
	daemon string
}

type Registry struct {
	hosts map[host]struct{}
}

// Parse loads comma-separated owner UUID:daemon ID pairs at startup.
// An unset configuration leaves ordinary installations unchanged.
func Parse(raw string) (*Registry, error) {
	if raw == "" {
		return nil, nil
	}
	hosts := make(map[host]struct{})
	for i, entry := range strings.Split(raw, ",") {
		owner, daemon, ok := strings.Cut(strings.TrimSpace(entry), ":")
		id, err := util.ParseUUID(owner)
		validOwner := err == nil && id.Bytes != [16]byte{} && strings.EqualFold(owner, util.UUIDToString(id))
		validDaemon := daemon != "" && daemon == strings.TrimSpace(daemon) && !strings.ContainsAny(daemon, "\r\n\x00")
		if !ok || !validOwner || !validDaemon {
			return nil, fmt.Errorf("invalid managed host at entry %d", i+1)
		}
		hosts[host{id, daemon}] = struct{}{}
	}
	return &Registry{hosts: hosts}, nil
}

func (r *Registry) BlocksCLIUpdate(owner pgtype.UUID, daemon pgtype.Text) bool {
	if r == nil || !daemon.Valid {
		return false
	}
	_, blocked := r.hosts[host{owner, daemon.String}]
	return blocked
}
