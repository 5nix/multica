DO $$
BEGIN
    LOCK TABLE team_task_fallback IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM team_task_fallback f JOIN agent_task_queue q ON q.id = f.task_id
               WHERE f.quota_wait <> '{}'::jsonb AND q.status IN ('queued','deferred')) THEN
        RAISE EXCEPTION 'Drain outstanding quota waits before rollback';
    END IF;
END $$;
ALTER TABLE team_task_fallback DROP COLUMN IF EXISTS quota_wait;
