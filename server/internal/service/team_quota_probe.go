package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/teamquota"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

var ErrQuotaBinding = errors.New("quota subscription binding changed")

// Both collectors use the same binding fence while holding the runtime lock.
// A login can arrive before the first quota window of a new generation.
func quotaBindingProbe(ctx context.Context, q *db.Queries, b teamquota.Binding, owner pgtype.UUID) (db.ListTeamQuotaProbesRow, error) {
	rows, err := q.ListTeamQuotaProbes(ctx, db.ListTeamQuotaProbesParams{WorkspaceID: b.WorkspaceID, RuntimeIds: []pgtype.UUID{b.RuntimeID}})
	if err != nil {
		return db.ListTeamQuotaProbesRow{}, err
	}
	if len(rows) != 1 || rows[0].OwnerID != owner || !quotaBindingCurrent(rows[0], b) {
		return db.ListTeamQuotaProbesRow{}, ErrQuotaBinding
	}
	return rows[0], nil
}

// Existing login reports may be newer than the last quota probe, or
// predate the first one. Neither path may reuse the old registration.
func quotaBindingCurrent(row db.ListTeamQuotaProbesRow, b teamquota.Binding) bool {
	return row.LoginGeneration <= b.Generation && (row.Generation < b.Generation ||
		(row.Generation == b.Generation && row.OwnerMatches && bytes.Equal(row.BindingHash, b.Fingerprint[:])))
}

// SaveTeamQuota runs inside a single transaction. Serialize on existing
// runtime rows even for a first observation, always in runtime ID order.
func SaveTeamQuota(ctx context.Context, q *db.Queries, batch []teamquota.Binding) error {
	slices.SortFunc(batch, func(a, b teamquota.Binding) int { return bytes.Compare(a.RuntimeID.Bytes[:], b.RuntimeID.Bytes[:]) })
	for _, b := range batch {
		rt, err := q.LockAgentRuntimeForAccessChange(ctx, b.RuntimeID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err != nil || rt.WorkspaceID != b.WorkspaceID || !rt.OwnerID.Valid || rt.Provider != b.Provider || b.LoginOwnerID.Valid && rt.OwnerID != b.LoginOwnerID {
			return ErrQuotaBinding
		}
		prior, err := quotaBindingProbe(ctx, q, b, rt.OwnerID)
		if err != nil {
			return err
		}
		if prior.Generation == b.Generation {
			if err := b.MergePrior(prior.Samples); err != nil {
				return err
			}
		}
		data, err := json.Marshal(b.Samples)
		if err != nil {
			return err
		}
		if err = q.SaveTeamQuotaProbe(ctx, db.SaveTeamQuotaProbeParams{WorkspaceID: b.WorkspaceID, RuntimeID: b.RuntimeID, OwnerID: rt.OwnerID, Generation: b.Generation, BindingHash: b.Fingerprint[:], Samples: data}); err != nil {
			return err
		}
	}
	return nil
}

// TeamQuotaView reads through the caller's transaction. Old instances must
// not reveal a newer binding's data, or re-use an earlier probe on rotation.
func TeamQuotaView(ctx context.Context, q *db.Queries, r *teamquota.Registry, ws pgtype.UUID) (*teamquota.Registry, error) {
	bindings := r.Snapshot(ws)
	if len(bindings) == 0 {
		return nil, nil
	}
	ids := make([]pgtype.UUID, 0, len(bindings))
	for _, b := range bindings {
		ids = append(ids, b.RuntimeID)
	}
	rows, err := q.ListTeamQuotaProbes(ctx, db.ListTeamQuotaProbesParams{WorkspaceID: ws, RuntimeIds: ids})
	if err != nil {
		return nil, err
	}
	byID := make(map[pgtype.UUID]db.ListTeamQuotaProbesRow, len(rows))
	for _, row := range rows {
		byID[row.RuntimeID] = row
	}
	visible := bindings[:0]
	var conflicts []teamquota.Binding
	for _, b := range bindings {
		row, ok := byID[b.RuntimeID]
		if !ok || !row.OwnerID.Valid || row.Provider != b.Provider || !quotaBindingCurrent(row, b) ||
			(b.LoginOwnerID.Valid && row.OwnerID != b.LoginOwnerID) {
			conflicts = append(conflicts, b)
			continue
		}
		b.SnapshotOwner = row.OwnerID
		if row.Generation == b.Generation {
			if err := b.MergePrior(row.Samples); err != nil {
				return nil, err
			}
		}
		visible = append(visible, b)
	}
	return teamquota.NewView(visible, conflicts...), nil
}
