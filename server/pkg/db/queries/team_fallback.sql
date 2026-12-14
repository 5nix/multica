-- name: GetTeamFallbackConfig :one
SELECT * FROM team_agent_fallback WHERE workspace_id = $1 AND agent_id = $2;

-- name: GetTeamTaskFallback :one
SELECT * FROM team_task_fallback WHERE task_id = $1 AND agent_id = $2;

-- name: RevokeTeamProjectInvocations :many
-- Run under the agent update lock after replacing its complete target set.
-- A workspace-to-member change preserves uninterrupted access for that member.
UPDATE team_task_fallback f
SET invocation_revoked = true
FROM agent_task_queue q JOIN agent a ON a.id = q.agent_id
WHERE a.workspace_id = @workspace_id AND a.id = @agent_id
  AND f.task_id = q.id AND f.agent_id = a.id AND f.workspace_id = a.workspace_id
  AND q.status IN ('queued','deferred','dispatched','running','waiting_local_directory')
  AND q.originator_user_id <> a.owner_id AND NOT f.invocation_revoked
  AND (f.release_project IS NOT NULL OR f.project_handoff IS NOT NULL
       OR COALESCE(q.context->>'chat_project_id',q.context->>'autopilot_project_id',q.context->>'project_id','') <> ''
       OR EXISTS (SELECT 1 FROM issue i WHERE i.id=q.issue_id AND i.workspace_id=a.workspace_id AND i.project_id IS NOT NULL))
  AND NOT EXISTS (
      SELECT 1 FROM agent_invocation_target target
      WHERE target.agent_id = a.id AND a.permission_mode = 'public_to'
        AND ((target.target_type='workspace' AND target.target_id=a.workspace_id)
          OR (target.target_type='member' AND target.target_id=q.originator_user_id))
  )
RETURNING f.task_id;

-- name: RetireProjectChatCheckouts :exec
-- The last resumable turn can be completed, still running or on a native
-- route. Retire only its checkout authority, keeping the transcript intact.
-- Never wait on a task lock while holding the agent in permission updates.
WITH withdrawn AS (
    SELECT t.id
    FROM agent a
    JOIN chat_session c ON c.workspace_id = a.workspace_id AND c.agent_id = a.id
    JOIN agent_task_queue t ON t.chat_session_id = c.id AND t.agent_id = a.id
    WHERE a.workspace_id = @workspace_id AND a.id = @agent_id
      AND c.creator_id <> a.owner_id AND t.channel_context_revision IS NULL
      AND t.context ? 'chat_project_id'
      -- A routed retry inherits its parent's context before it runs. The
      -- route's revocation flag already fences that pending dispatch.
      AND ((t.context ? 'chat_checkout' AND (t.started_at IS NOT NULL OR t.status='completed')) OR
           (t.status IN ('queued','deferred','dispatched','waiting_local_directory')
            AND NOT (t.context ? 'team_fallback') AND NOT (t.context ? 'chat_invocation_revoked')))
      AND NOT EXISTS (
          SELECT 1 FROM agent_invocation_target target
          WHERE target.agent_id = a.id AND a.permission_mode = 'public_to'
            AND ((target.target_type='workspace' AND target.target_id=a.workspace_id)
              OR (target.target_type='member' AND target.target_id=c.creator_id))
      )
    ORDER BY t.id
    FOR NO KEY UPDATE OF t NOWAIT
)
UPDATE agent_task_queue q
SET context = (q.context - 'chat_checkout') || '{"chat_invocation_revoked":true}'::jsonb
FROM withdrawn WHERE q.id = withdrawn.id;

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
(task_id,workspace_id,agent_id,owner_id,root_task_id,version,candidates,row_index,retries,waiting,reason,project_handoff)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12);

-- name: SetTeamTaskFallback :one
WITH selected AS (
    UPDATE team_task_fallback f SET row_index = @row_index, waiting = @waiting, retries = @retries, reason = @reason,
        quota_wait = COALESCE(sqlc.narg(quota_wait)::jsonb, '{}'::jsonb)
    WHERE f.task_id = @task_id AND f.agent_id = @agent_id AND f.workspace_id = @workspace_id
    RETURNING f.task_id
)
UPDATE agent_task_queue q SET runtime_id = @runtime_id,
    context=(CASE WHEN jsonb_typeof(q.context)='object' THEN q.context ELSE '{}'::jsonb END) || '{"team_fallback":true}'::jsonb,
    session_id=CASE WHEN @fresh::boolean THEN NULL ELSE q.session_id END,
    work_dir=CASE WHEN @fresh::boolean THEN NULL ELSE q.work_dir END,
    -- A new board request can land on the same backup as its predecessor.
    -- Clear copied paths, but let claim verify that specific checkout.
    force_fresh_session=q.force_fresh_session OR (@fresh::boolean AND (
        q.retry_of_task_id IS NOT NULL OR q.rerun_of_task_id IS NOT NULL OR NOT EXISTS (
            SELECT 1 FROM issue i JOIN project_resource r ON r.project_id=i.project_id AND r.workspace_id=i.workspace_id
            WHERE i.id=q.issue_id AND i.workspace_id = @workspace_id AND r.resource_type='github_repo'
        )
    ))
WHERE q.id IN (SELECT task_id FROM selected) AND q.agent_id = @agent_id
  AND q.status IN ('queued','deferred') AND q.started_at IS NULL
  AND lock_task_owner_rows(q.agent_id, q.issue_id, @runtime_id)
RETURNING q.*;

-- name: ListTeamFallbackPending :many
-- Start with active queue rows. Healthy choices need no agent lock or
-- transaction during an idle poll, including a poll from another candidate.
SELECT f.task_id, f.agent_id, f.workspace_id, q.runtime_id,
       f.waiting, f.owner_id, f.version, f.row_index, f.invocation_revoked,
       (CASE WHEN f.waiting THEN f.candidates END)::jsonb AS wait_candidates,
       (CASE WHEN f.waiting THEN f.quota_wait END)::jsonb AS wait_quota,
       COALESCE(f.candidates->f.row_index->>'provider','')::text AS provider,
       COALESCE(f.candidates->f.row_index->>'model','')::text AS model,
       (CASE WHEN f.waiting THEN false ELSE team_fallback_permits(q.id,q.agent_id,q.runtime_id) END)::boolean AS permitted,
       COALESCE(login.expired,false)::boolean AS login_expired,
       rl.snapshot, rl.updated_at
FROM agent_task_queue q
JOIN team_task_fallback f ON q.id=f.task_id AND q.agent_id=f.agent_id
LEFT JOIN team_runtime_login login ON login.workspace_id=f.workspace_id AND login.runtime_id=q.runtime_id
LEFT JOIN runtime_rate_limit rl ON rl.runtime_id=q.runtime_id AND rl.workspace_id=f.workspace_id
WHERE (q.status='queued' OR (q.status='deferred' AND q.fire_at <= now()))
  AND q.context ? 'team_fallback'
  AND (q.runtime_id = ANY(@runtime_ids::uuid[]) OR EXISTS (
      SELECT 1 FROM jsonb_array_elements(f.candidates) AS candidate
      WHERE candidate->>'runtime_id' = ANY(@runtime_keys::text[])
  ))
ORDER BY q.priority DESC, q.created_at, q.id;

-- name: LockTeamFallbackPending :one
SELECT q.* FROM agent_task_queue q
WHERE q.id=$1 AND q.agent_id=$2 AND q.context ? 'team_fallback'
  AND (q.status='queued' OR (q.status='deferred' AND q.fire_at <= now()))
FOR UPDATE SKIP LOCKED;

-- name: FailInvalidTeamFallback :many
-- An offline runtime can recover. A withdrawn grant or a removed row
-- instead retires the pending slot, including when no daemon is polling.
WITH victims AS (
    SELECT q.id FROM agent_task_queue q
    WHERE q.status IN ('queued','deferred') AND q.context ? 'team_fallback'
      AND (@sweep::boolean OR q.id = ANY(@task_ids::uuid[]))
      AND (NOT @enabled::boolean OR NOT team_fallback_authorized(q.id,q.agent_id,q.runtime_id,false)
           OR EXISTS (SELECT 1 FROM team_task_fallback f WHERE f.task_id=q.id AND f.agent_id=q.agent_id AND f.invocation_revoked))
    ORDER BY q.created_at, q.id
    LIMIT @max_per_tick::int
    FOR UPDATE OF q SKIP LOCKED
)
UPDATE agent_task_queue t SET status='failed',completed_at=now(),prepare_lease_expires_at=NULL,
    failure_reason='invalid_task_identity',error='The selected execution settings are no longer available.'
FROM victims v WHERE t.id=v.id AND t.status IN ('queued','deferred')
RETURNING t.*;

-- name: SetTeamFallbackReleaseGrant :execrows
-- Written within the same transaction as token issuance and the dispatch fence.
UPDATE team_task_fallback
SET reason = CASE WHEN reason = 'project_worker_upgrade' THEN 'initial' ELSE reason END,
    release_runtime_id = sqlc.narg(release_runtime_id),
    release_dispatched_at = sqlc.narg(release_dispatched_at),
    release_project = sqlc.narg(release_project)
WHERE task_id = @task_id AND workspace_id = @workspace_id AND agent_id = @agent_id;

-- name: RememberTeamChatCheckout :execrows
-- Store the identity of the delivered checkout, never a repository URL or file.
UPDATE agent_task_queue t
SET context = COALESCE(t.context, '{}'::jsonb) || jsonb_build_object('chat_checkout', @checkout::text)
FROM chat_session c
WHERE t.id = @task_id AND t.agent_id = @agent_id AND t.chat_session_id = c.id
  AND c.workspace_id = @workspace_id AND c.project_id = @project_id AND c.agent_id = t.agent_id
  AND NOT COALESCE(t.context ? 'chat_invocation_revoked', false)
  AND t.status = 'dispatched' AND t.dispatched_at = @dispatched_at AND t.runtime_id = @runtime_id;

-- name: LatestTeamFallbackChatTurn :one
-- A sessionless terminal turn must also displace the older resume pointer.
SELECT t.runtime_id, t.session_id, t.work_dir, t.session_rollout_missing,
    COALESCE(t.context->>'chat_project_id','')::text AS project_id,
    COALESCE(t.context->>'chat_checkout','')::text AS checkout,
    COALESCE(t.context ? 'chat_invocation_revoked', false)::boolean AS invocation_revoked,
    EXISTS (
        SELECT 1 FROM agent a
        JOIN member m ON m.workspace_id = c.workspace_id AND m.user_id IN (a.owner_id, c.creator_id)
        LEFT JOIN project_member pm ON pm.project_id = c.project_id AND pm.workspace_id = c.workspace_id AND pm.user_id = m.user_id
        WHERE a.id = t.agent_id AND c.project_id IS NOT NULL
          AND GREATEST(m.created_at, pm.created_at) > t.dispatched_at
    ) AS rejoined,
    EXISTS (
        SELECT 1 FROM agent_task_queue child
        WHERE child.retry_of_task_id = t.id AND child.chat_session_id = c.id
          AND child.context ? 'team_fallback' AND child.context ? 'chat_project_id'
    ) AS superseded
FROM agent_task_queue t
JOIN chat_session c ON c.id = t.chat_session_id AND c.agent_id = t.agent_id
WHERE c.id = @chat_session_id AND c.workspace_id = @workspace_id AND c.agent_id = @agent_id
  AND t.status IN ('completed', 'failed', 'cancelled')
  AND (t.started_at IS NOT NULL OR t.status = 'completed')
  AND t.regenerate_quick_actions_for IS NULL
ORDER BY COALESCE(t.completed_at, t.started_at, t.dispatched_at, t.created_at) DESC, t.id DESC
LIMIT 1;

-- name: GetChatSessionForClaim :one
-- Keep checking provenance after removing a project or disabling fallback.
-- A later native turn can still find the old directory in task history.
SELECT sqlc.embed(c), EXISTS (
    SELECT 1 FROM agent_task_queue t
    WHERE t.chat_session_id = c.id AND t.agent_id = c.agent_id
      AND (t.context ? 'team_fallback' OR t.context ? 'chat_project_id' OR t.context ? 'chat_checkout')
) AS scoped_history
FROM chat_session c WHERE c.id = @id;

-- name: ReplaceTeamFallbackChatPointer :exec
-- A directory alone cannot complete a pointer from a different attempt.
UPDATE chat_session SET session_id = sqlc.narg(session_id),
    work_dir = sqlc.narg(work_dir), runtime_id = sqlc.narg(runtime_id),
    updated_at = now()
WHERE id = @id AND agent_id = @agent_id;

-- name: TeamFallbackDocPermitted :one
-- Repeat the workspace and author checks when a discussion changes hands.
SELECT EXISTS (
    SELECT 1 FROM doc d
    JOIN agent a ON a.workspace_id = d.workspace_id AND a.id = @agent_id
    JOIN doc_comment root ON root.doc_id = d.id AND root.workspace_id = d.workspace_id
    JOIN doc_comment c ON c.doc_id = d.id AND c.workspace_id = d.workspace_id
    JOIN member m ON m.workspace_id = d.workspace_id AND m.user_id = c.author_id
    WHERE d.id = @doc_id AND d.workspace_id = @workspace_id AND d.visibility = 'workspace'
      AND root.id = @thread_id AND root.parent_id IS NULL
      AND c.id = @comment_id AND (c.id = root.id OR c.parent_id = root.id)
      AND c.author_type = 'member' AND c.author_id = @user_id
      AND m.role IN ('owner', 'admin', 'member')
);

-- name: CanReuseTeamBoardTurn :one
-- A follow-up needs the latest completed turn, even when an intervening
-- attempt had no session. A manual rerun may select an older terminal
-- attempt, but it must meet the same ownership and membership checks.
WITH selected AS (
    SELECT q.id, q.status, q.dispatched_at, q.originator_user_id,
           COALESCE((q.issue_snapshot->>'board_route')::uuid, q.id) AS route_id
    FROM agent_task_queue q
    WHERE q.agent_id = @agent_id AND q.issue_id = @issue_id
      AND (NOT @explicit_source::boolean OR q.id = @candidate)
      AND q.status IN ('completed','failed','cancelled')
      AND (q.started_at IS NOT NULL OR q.status = 'completed')
      AND COALESCE(q.context->>'type','') <> 'triage'
    ORDER BY COALESCE(q.completed_at, q.started_at, q.dispatched_at, q.created_at) DESC, q.id DESC
    LIMIT 1
)
SELECT EXISTS (
    SELECT 1 FROM selected t
    JOIN agent_task_queue origin ON origin.id=t.route_id AND origin.issue_id = @issue_id AND origin.agent_id = @agent_id
    JOIN team_task_fallback f ON f.task_id=origin.id AND f.agent_id = @agent_id AND f.workspace_id = @workspace_id
    JOIN agent a ON a.id=f.agent_id AND a.workspace_id=f.workspace_id AND a.owner_id=f.owner_id
    WHERE t.id = @candidate::uuid AND (@explicit_source::boolean OR t.status='completed')
      AND t.dispatched_at IS NOT NULL AND origin.dispatched_at IS NOT NULL AND NOT f.invocation_revoked
      AND NOT EXISTS (
          SELECT 1 FROM member m
          LEFT JOIN project_member pm ON pm.user_id=m.user_id AND pm.workspace_id=m.workspace_id AND pm.project_id = @project_id
          WHERE m.workspace_id=f.workspace_id AND m.user_id IN (a.owner_id,origin.originator_user_id,t.originator_user_id,@requester)
            AND GREATEST(m.created_at,pm.created_at)>origin.dispatched_at
      )
);

-- name: HasRoutedIssueHistory :one
-- A native continuation can inherit a directory from an older routed turn.
SELECT EXISTS (
    SELECT 1 FROM agent_task_queue q
    JOIN agent a ON a.id = q.agent_id
    WHERE q.agent_id = @agent_id AND q.issue_id = @issue_id
      AND a.workspace_id = @workspace_id AND q.context ? 'team_fallback'
);

-- name: ClearTerminalProjectHandoffs :exec
UPDATE team_task_fallback AS route
SET project_handoff = NULL, release_project = NULL
FROM agent_task_queue AS task
WHERE task.id = ANY(sqlc.arg(task_ids)::uuid[]) AND task.id = route.task_id
  AND task.agent_id = route.agent_id AND task.status IN ('completed', 'failed', 'cancelled')
  AND (route.project_handoff IS NOT NULL OR route.release_project IS NOT NULL);

-- name: ActiveTeamTaskSuccessor :one
SELECT child.id
FROM agent_task_queue parent
JOIN team_task_fallback original ON original.task_id = parent.id AND original.agent_id = parent.agent_id
JOIN agent_task_queue child ON child.agent_id = parent.agent_id
JOIN team_task_fallback next_route ON next_route.task_id = child.id AND next_route.agent_id = child.agent_id
    AND next_route.workspace_id = original.workspace_id AND next_route.root_task_id = original.root_task_id
WHERE parent.id = @task_id AND parent.status = 'failed'
  AND child.attempt > parent.attempt AND child.retry_of_task_id IS NOT NULL
  AND child.status IN ('queued', 'deferred', 'dispatched', 'running', 'waiting_local_directory')
  AND (parent.issue_id IS NOT NULL OR parent.chat_session_id IS NOT NULL OR parent.doc_id IS NOT NULL OR parent.autopilot_run_id IS NOT NULL
       OR (parent.context->>'type' = 'quick_create' AND child.context->>'type' = 'quick_create'
           AND parent.context->>'requester_id' = parent.originator_user_id::text
           AND child.context->>'requester_id' = parent.context->>'requester_id'
           AND child.originator_user_id = parent.originator_user_id
           AND child.context->>'project_id' = parent.context->>'project_id'))
  AND child.autopilot_run_id IS NOT DISTINCT FROM parent.autopilot_run_id
  AND child.issue_id IS NOT DISTINCT FROM parent.issue_id
  AND child.chat_session_id IS NOT DISTINCT FROM parent.chat_session_id
  AND child.chat_input_task_id IS NOT DISTINCT FROM parent.chat_input_task_id
  AND child.doc_id IS NOT DISTINCT FROM parent.doc_id
  AND child.doc_thread_id IS NOT DISTINCT FROM parent.doc_thread_id
  AND child.doc_comment_id IS NOT DISTINCT FROM parent.doc_comment_id;

-- name: GetContinuousHandoffProject :one
-- Rejoining must not revive a previous execution's file grant. Compare
-- against the original dispatch, even after several retries or a requeue.
SELECT p.id, ap.id AS automation_id, ap.title AS automation_title, ap.description AS automation_description
FROM team_task_fallback route
JOIN agent_task_queue root ON root.id = route.root_task_id AND root.agent_id = route.agent_id
LEFT JOIN issue i ON i.id = root.issue_id AND i.workspace_id = route.workspace_id
    AND root.chat_session_id IS NULL AND i.id = @issue_id
LEFT JOIN chat_session c ON c.id = root.chat_session_id AND c.workspace_id = route.workspace_id
    AND root.issue_id IS NULL AND c.agent_id = root.agent_id AND c.creator_id = root.initiator_user_id
    AND c.id = @chat_session_id AND root.chat_input_task_id = root.id AND root.id = @chat_input_task_id
    AND c.project_id::text = root.context->>'chat_project_id'
LEFT JOIN autopilot_run r ON r.id = root.autopilot_run_id AND r.id = @autopilot_run_id
    AND root.issue_id IS NULL AND root.chat_session_id IS NULL
    AND r.task_id = route.task_id AND r.status = 'running'
LEFT JOIN autopilot ap ON ap.id = r.autopilot_id AND ap.workspace_id = route.workspace_id
    AND ap.assignee_id = root.agent_id AND ap.assignee_type = 'agent' AND ap.execution_mode = 'run_only'
    AND ap.project_id::text = root.context->>'autopilot_project_id'
JOIN project p ON p.id = COALESCE(i.project_id, c.project_id, ap.project_id) AND p.workspace_id = route.workspace_id
WHERE route.task_id = @task_id AND route.workspace_id = @workspace_id
  AND route.agent_id = @agent_id
  AND NOT EXISTS (
    SELECT 1 FROM unnest(@principals::uuid[]) AS actor(user_id)
    LEFT JOIN member m ON m.workspace_id = p.workspace_id AND m.user_id = actor.user_id
    LEFT JOIN project_member pm ON pm.workspace_id = p.workspace_id
      AND pm.project_id = p.id AND pm.user_id = actor.user_id
    WHERE actor.user_id IS NOT NULL AND (
      m.id IS NULL OR m.created_at > COALESCE(root.dispatched_at, root.created_at)
      OR ((p.visibility = 'private' OR m.role = 'guest') AND
          (pm.user_id IS NULL OR pm.created_at > COALESCE(root.dispatched_at, root.created_at)))
    )
  );

-- name: LockTeamAutopilotRetry :one
-- Hold the active run through child insertion and relinking. A retired
-- attempt must not change a terminal run or claim another dispatch.
SELECT id FROM autopilot_run
WHERE id = @run_id AND task_id = @task_id AND status = 'running'
FOR NO KEY UPDATE;

-- name: HasTeamExecutionSupplement :one
SELECT EXISTS (
  SELECT 1 FROM task_supplement s WHERE s.workspace_id = @workspace_id AND s.task_id = @task_id
  UNION ALL
  SELECT 1 FROM chat_task_supplement c WHERE c.workspace_id = @workspace_id AND c.task_id = @task_id
);
