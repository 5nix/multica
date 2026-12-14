-- name: GetTeamRuntimeLogin :one
SELECT * FROM team_runtime_login WHERE workspace_id=$1 AND runtime_id=$2;

-- name: SaveTeamRuntimeLogin :exec
INSERT INTO team_runtime_login(workspace_id,runtime_id,owner_id,provider,generation,observed_at,expired)
VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (workspace_id,runtime_id) DO UPDATE SET
owner_id=EXCLUDED.owner_id,provider=EXCLUDED.provider,generation=EXCLUDED.generation,
observed_at=EXCLUDED.observed_at,expired=EXCLUDED.expired;

-- name: ListTeamLoginAdmins :many
SELECT user_id FROM member WHERE workspace_id=$1 AND role IN ('owner','admin')
ORDER BY user_id FOR SHARE;
