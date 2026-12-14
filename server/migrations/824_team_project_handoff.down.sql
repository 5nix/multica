DO $$
BEGIN
    LOCK TABLE team_task_fallback IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM team_task_fallback f JOIN agent_task_queue q ON q.id = f.task_id
               WHERE (f.release_project IS NOT NULL OR f.project_handoff IS NOT NULL)
               AND q.status IN ('queued','deferred','dispatched','running','waiting_local_directory')) THEN
        RAISE EXCEPTION 'Drain active project handoffs before rollback';
    END IF;
END $$;
ALTER TABLE team_task_fallback
    DROP COLUMN IF EXISTS release_project,
    DROP COLUMN IF EXISTS project_handoff;
