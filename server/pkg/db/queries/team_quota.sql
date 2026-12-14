-- name: ListTeamQuotaProbes :many
-- Registration still needs a current runtime owner before the first sample.
SELECT r.id AS runtime_id, r.owner_id, r.provider,
    COALESCE(l.generation, 0)::bigint AS login_generation,
    COALESCE(p.generation, 0)::bigint AS generation, p.binding_hash, p.samples,
    COALESCE(p.owner_id = r.owner_id, false)::boolean AS owner_matches
FROM agent_runtime r
LEFT JOIN team_quota_probe p ON p.runtime_id = r.id AND p.workspace_id = r.workspace_id
LEFT JOIN team_runtime_login l ON l.runtime_id = r.id AND l.workspace_id = r.workspace_id
WHERE r.workspace_id=$1 AND r.id = ANY(@runtime_ids::uuid[]);

-- name: SaveTeamQuotaProbe :exec
INSERT INTO team_quota_probe(workspace_id,runtime_id,owner_id,generation,binding_hash,samples)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (workspace_id,runtime_id) DO UPDATE SET
    owner_id = excluded.owner_id,
    generation = excluded.generation,
    binding_hash = excluded.binding_hash,
    samples = excluded.samples;
