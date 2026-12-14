DO $$
BEGIN
    LOCK TABLE team_task_fallback IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM team_task_fallback f JOIN agent_task_queue q ON q.id = f.task_id
               WHERE f.invocation_revoked
                 AND q.status IN ('queued','deferred','dispatched','running','waiting_local_directory')) THEN
        RAISE EXCEPTION 'Drain revoked project dispatches before rollback';
    END IF;
END $$;
ALTER TABLE team_task_fallback DROP COLUMN IF EXISTS invocation_revoked;
