-- name: GetTeamFallbackConfig :one
SELECT * FROM team_agent_fallback WHERE workspace_id = $1 AND agent_id = $2;

-- name: GetTeamTaskFallback :one
SELECT * FROM team_task_fallback WHERE task_id = $1 AND agent_id = $2;

-- name: TeamTaskFallbackPermitted :one
SELECT team_fallback_permits(@task_id::uuid, @agent_id::uuid, @runtime_id::uuid)::boolean AS allowed;

-- name: HasTeamFallbackCandidate :one
SELECT EXISTS (
  SELECT 1 FROM agent_task_queue q
  WHERE q.agent_id = @agent_id AND q.runtime_id = @runtime_id
    AND q.status='queued' AND q.context ? 'team_fallback'
    AND team_fallback_permits(q.id, q.agent_id, q.runtime_id)
);

-- name: InsertTeamTaskFallback :exec
INSERT INTO team_task_fallback
(task_id,workspace_id,agent_id,owner_id,root_task_id,version,candidates,row_index,retries,waiting,reason)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11);

-- name: SetTeamTaskFallback :one
WITH selected AS (
    UPDATE team_task_fallback f SET row_index = @row_index, waiting = @waiting, retries = @retries, reason = @reason
    WHERE f.task_id = @task_id AND f.agent_id = @agent_id AND f.workspace_id = @workspace_id
    RETURNING f.task_id
)
UPDATE agent_task_queue q SET runtime_id = @runtime_id,
    context=(CASE WHEN jsonb_typeof(q.context)='object' THEN q.context ELSE '{}'::jsonb END) || '{"team_fallback":true}'::jsonb,
    session_id=CASE WHEN @fresh::boolean THEN NULL ELSE q.session_id END,
    work_dir=CASE WHEN @fresh::boolean THEN NULL ELSE q.work_dir END,
    force_fresh_session=q.force_fresh_session OR @fresh::boolean
WHERE q.id IN (SELECT task_id FROM selected) AND q.agent_id = @agent_id
  AND q.status IN ('queued','deferred') AND q.started_at IS NULL
  AND lock_task_owner_rows(q.agent_id, q.issue_id, @runtime_id)
RETURNING q.*;

-- name: ListTeamFallbackPending :many
SELECT f.task_id, f.agent_id FROM team_task_fallback f
JOIN agent_task_queue q ON q.id=f.task_id AND q.agent_id=f.agent_id
WHERE q.status='queued' AND q.context ? 'team_fallback'
  AND EXISTS (
      SELECT 1 FROM jsonb_array_elements(f.candidates) AS candidate
      WHERE (candidate->>'runtime_id')::uuid = ANY(@runtime_ids::uuid[])
  )
ORDER BY q.priority DESC, q.created_at, q.id;

-- name: LockTeamFallbackPending :one
SELECT q.* FROM agent_task_queue q
WHERE q.id=$1 AND q.agent_id=$2 AND q.status='queued' AND q.context ? 'team_fallback'
FOR UPDATE SKIP LOCKED;
