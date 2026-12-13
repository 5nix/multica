-- name: GetTeamQuotaProbe :one
SELECT * FROM team_quota_probe WHERE workspace_id=$1 AND runtime_id=$2;

-- name: ListTeamQuotaProbes :many
SELECT p.*, COALESCE(p.owner_id = r.owner_id, false)::boolean AS owner_matches
FROM team_quota_probe p
LEFT JOIN agent_runtime r ON r.id = p.runtime_id AND r.workspace_id = p.workspace_id
WHERE p.workspace_id=$1 AND p.runtime_id = ANY(@runtime_ids::uuid[]);

-- name: SaveTeamQuotaProbe :exec
INSERT INTO team_quota_probe(workspace_id,runtime_id,owner_id,generation,binding_hash,samples)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (workspace_id,runtime_id) DO UPDATE SET
    owner_id = excluded.owner_id,
    generation = excluded.generation,
    binding_hash = excluded.binding_hash,
    samples = excluded.samples;
