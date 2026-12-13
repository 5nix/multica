-- name: WatchPersonalAuthority :one
-- A later admission shares this value until the corresponding authority
-- changes. Never restore a stamp from a client or an earlier admission.
INSERT INTO team_personal_watch (workspace_id,resource_id,kind,subject_id)
VALUES ($1,$2,$3,$4)
ON CONFLICT (workspace_id,resource_id,kind,subject_id)
DO UPDATE SET stamp = team_personal_watch.stamp
RETURNING stamp;

-- name: PersonalAuthorityCurrent :one
SELECT count(*) = cardinality(@stamps::uuid[]) AS current
FROM team_personal_watch w
WHERE w.workspace_id = @workspace_id AND w.resource_id = ANY(@resources::uuid[])
  AND w.stamp = ANY(@stamps::uuid[]);
