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

-- name: ReservePersonalController :one
-- Unlike shared permission watches, one task has exactly one controller.
-- A lost connection cannot prove the previous controller has stopped.
INSERT INTO team_personal_watch (workspace_id, resource_id, kind, subject_id, stamp)
VALUES (@workspace_id, @task_id, 'controller', @task_id, @stamp)
ON CONFLICT DO NOTHING
RETURNING stamp;

-- name: ReleasePersonalController :execrows
DELETE FROM team_personal_watch
WHERE workspace_id = @workspace_id AND resource_id = @task_id
  AND kind = 'controller' AND subject_id = @task_id AND stamp = @stamp;
