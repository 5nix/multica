-- Earlier routed queues did not persist which window caused a wait. Even
-- an initial selection could be waiting on a limit. Never synthesize a
-- recovery signal or turn an unresolved wait into an unrestricted claim.
DO $$
BEGIN
    LOCK TABLE team_task_fallback IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM team_task_fallback f JOIN agent_task_queue q ON q.id = f.task_id
               WHERE f.waiting AND q.status IN ('queued','deferred')) THEN
        RAISE EXCEPTION 'Drain outstanding routed waits before upgrading quota tracking';
    END IF;
END $$;

-- A dropped or expired observation must not release an existing quota wait.
-- Keep the evidence private to the routed task and out of the agent settings.
ALTER TABLE team_task_fallback
    ADD COLUMN quota_wait jsonb NOT NULL DEFAULT '{}'::jsonb
    CHECK (jsonb_typeof(quota_wait) = 'object');
