DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM agent_task_queue WHERE context ? 'team_fallback'
               AND status IN ('queued','deferred','dispatched','running','waiting_local_directory')) THEN
        RAISE EXCEPTION 'Drain outstanding routed tasks before rollback';
    END IF;
END $$;
ALTER TABLE team_task_fallback
    DROP COLUMN IF EXISTS release_runtime_id,
    DROP COLUMN IF EXISTS release_dispatched_at;
